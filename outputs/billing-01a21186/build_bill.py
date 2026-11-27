#!/usr/bin/env python3
"""将 new-api CSV/TSV 消费日志汇总到 tailin_mass 账单模板。

Python >= 3.10; 安装依赖: python3 -m pip install 'openpyxl>=3.1,<4'
示例:
  python3 build_bill.py --template 模板.xlsx --logs 日志1.csv 日志2.csv \
    --output 账单.xlsx --username mrpoola --group vertex_gemini \
    --start 2026-11-15 --end 2026-11-22

--end 是不包含的结束日期，按 Asia/Shanghai 分日。默认费用为保留记录的
SUM(quota) / quota_per_unit，不使用模板旧价格，不执行日志中的表达式。
--price-override gemini-4-carbon=2,10,0.1 可按指定输入/输出/缓存价格重新出账。
单位为 USD/百万 tokens，作为最终结算单价；思考按输出价格计入，原工具费保留。
改价费用按完整 token 数用 Decimal 计算，不逐请求舍入到 quota；报告保留原扣费。
--settlement-percent 185 可补充整张账单的折后比例和折后金额（当前费用乘 1.85）。
折后比例在累计账单 X2 统一设置，日账单和累计账单通过公式联动。
默认 type IN (2,8)，计入 quota > 0 的流式失败，排除未扣费的流式失败。
--stream-errors exclude 排除全部流式失败；all 则连未扣费的失败也计入次数。
--include-stream-errors 是 --stream-errors all 的兼容写法。
缺少状态不能证明完整成功，账单次数列使用“消费调用次数”。

默认适用于 Gemini：prompt_tokens 包含缓存，completion_tokens 包含思考。
输入展示为扣除缓存读取/写入后的数量；思考缺失时保留完整输出并填模板空值。
未指定改价的模型仅展示日志表达式基础单价，费用仍按实际 quota 汇总。
非 Gemini 数据请明确选择 --input-semantics，未知单价显示模板空值。

逐行读取，SQLite 临时文件按日志 id 去重。同 id 内容冲突、坏 JSON、非法
金额/数量会中止，不静默漏账。输入文件必须来自同一个日志数据库。
生成 XLSX 和同名 .report.json；可额外通过 --cleaned-csv 导出清洗明细。
使用 mysql --batch 导出的 TSV 时，加 --mysql-batch 还原其反斜杠转义。
"""

from __future__ import annotations

import argparse
import base64
import binascii
import csv
import hashlib
import json
import re
import shutil
import sqlite3
import sys
import tempfile
import time
import zipfile
from collections import Counter, defaultdict
from copy import copy
from dataclasses import dataclass, field
from datetime import datetime, timedelta
from decimal import Decimal, InvalidOperation
from functools import lru_cache
from pathlib import Path
from xml.etree import ElementTree as ET
from zoneinfo import ZoneInfo

import openpyxl
from openpyxl.styles import Alignment, Font, PatternFill
from openpyxl.utils import get_column_letter
from openpyxl.workbook.properties import CalcProperties

MILLION = Decimal(1_000_000)
HEADERS = ['供应商主体名称', '官方模型名称', '渠道来源', '计费类型', '计费sku项',
           '成功调用次数', '输入tokens', '输入tokens单价', '输出tokens', '输出tokens单价',
           '缓存tokens', '缓存tokens单价', '思考tokens', '思考tokens单价',
           '5m缓存创建tokens', '5m缓存创建tokens单价', '1h缓存创建tokens',
           '1h缓存创建tokens单价', '消耗成本', '货币单位']
REQUIRED = {'id', 'created_at', 'type', 'username', 'model_name', 'quota',
            'prompt_tokens', 'completion_tokens', 'group', 'other'}
MISSING = {'', 'NULL', 'null', r'\N', r'\\N'}
INTEGER = re.compile(r'\d+')
NUMBER = r'(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?'
TIER = re.compile(r'(?:v1:)?\s*tier\(\s*("(?:[^"\\]|\\.)*")\s*,\s*([^()]*)\s*\)\s*')
TERM = re.compile(rf'(p|c|cr|cc|cc1h|ai)\s*\*\s*({NUMBER})')


def integer(value, field_name):
    text = str(value).strip()
    if not INTEGER.fullmatch(text):
        raise ValueError(f'{field_name} 必须是非负整数，收到 {text[:80]!r}')
    return int(text)


def optional_count(other, name):
    value = other.get(name)
    if value is None or str(value).strip() in MISSING:
        return None
    return integer(value, name)


def parse_price_override(value):
    model, separator, numbers = value.partition('=')
    try:
        prices = tuple(Decimal(part.strip()) for part in numbers.split(','))
    except InvalidOperation as exc:
        raise argparse.ArgumentTypeError('改价格式应为 模型=输入价,输出价,缓存价') from exc
    if (not separator or not model.strip() or len(prices) != 3
            or any(not price.is_finite() or price < 0 for price in prices)):
        raise argparse.ArgumentTypeError('改价必须指定模型和三个有限非负单价，单位 USD/百万 tokens')
    return model.strip(), prices


def repriced_token_cost(tokens, other, prices):
    """Contract token prices plus separately preserved, logged tool charges."""
    if tokens[0] is None or tokens[2] is None:
        raise ValueError('改价需要完整的输入和缓存数量，不能按缺失值出账')
    if any(optional_count(other, name) for name in (
            'cache_write_tokens', 'cache_creation_tokens', 'cache_creation_tokens_5m',
            'cache_creation_tokens_1h', 'cache_creation_tokens_12h')):
        raise ValueError('三项改价未指定缓存创建价格，不能省略该费用')
    full_output = tokens[1] + (tokens[3] or 0)
    token_cost = (Decimal(tokens[0])*prices[0] + Decimal(full_output)*prices[1]
                  + Decimal(tokens[2])*prices[2]) / MILLION
    tool_fee = Decimal(0)
    for item in other.get('tool_surcharges', []):
        count = integer(item['count'], 'tool_surcharges.count')
        price = Decimal(str(item['price']))
        ratio = Decimal(str(other['group_ratio']))
        if any(not value.is_finite() or value < 0 for value in (price, ratio)):
            raise ValueError('工具价格或分组倍率非法')
        # service/text_quota.go: tool prices are USD per 1,000 calls.
        tool_fee += Decimal(count) * price * ratio / 1000
    return token_cost + tool_fee, tool_fee


@lru_cache(maxsize=2048)
def linear_prices(encoded):
    """Only recognize a complete, simple tier; never evaluate untrusted code."""
    try:
        expression = base64.b64decode(encoded, validate=True).decode('utf-8')
    except (ValueError, UnicodeError, binascii.Error):
        return '', None
    match = TIER.fullmatch(expression.strip())
    if not match:
        return expression, None
    prices = {}
    for term in match[2].split('+'):
        part = TERM.fullmatch(term.strip())
        if not part:
            return expression, None
        price = Decimal(part[2])
        if not price.is_finite() or price < 0:
            return expression, None
        prices[part[1]] = prices.get(part[1], Decimal(0)) + price
    return expression, prices


@dataclass
class Aggregate:
    calls: int = 0
    quota: int = 0
    cost_usd: Decimal = Decimal(0)
    tool_fee_usd: Decimal = Decimal(0)
    # Uncached input, non-reasoning output if separable, cache, reasoning, 5m, 1h.
    tokens: list = field(default_factory=lambda: [0] * 6)

    def add(self, quota, tokens, cost_usd, tool_fee_usd=Decimal(0)):
        self.calls += 1
        self.quota += quota
        self.cost_usd += cost_usd
        self.tool_fee_usd += tool_fee_usd
        for i, value in enumerate(tokens):
            if value is None or self.tokens[i] is None:
                self.tokens[i] = None
            else:
                self.tokens[i] += value


def token_breakdown(row, other, semantics):
    prompt = integer(row['prompt_tokens'], 'prompt_tokens')
    completion = integer(row['completion_tokens'], 'completion_tokens')
    cache = optional_count(other, 'cache_tokens')
    short = optional_count(other, 'cache_creation_tokens_5m')
    long = optional_count(other, 'cache_creation_tokens_1h')
    write_total = optional_count(other, 'cache_write_tokens')
    if write_total is None:
        write_total = optional_count(other, 'cache_creation_tokens')
    if write_total is None:
        write_total = (short or 0) + (long or 0)
    if (short or 0) + (long or 0) > write_total:
        raise ValueError('缓存写入分项超过缓存写入总量')
    if semantics == 'inclusive':
        uncached = None if cache is None else prompt - cache - write_total
        if uncached is not None and uncached < 0:
            raise ValueError('缓存数量超过 prompt_tokens，需核对输入语义')
    else:
        uncached = prompt
    reasoning = optional_count(other, 'reasoning_tokens')
    if reasoning is not None and reasoning > completion:
        raise ValueError('reasoning_tokens 超过 completion_tokens')
    output = completion if reasoning is None else completion - reasoning
    return [uncached, output, cache, reasoning, short, long]


def read_rows(path, encoding, delimiter, mysql_batch=False):
    with path.open('r', encoding=encoding, newline='') as handle:
        header_line = handle.readline()
        selected = delimiter or ('\t' if '\t' in header_line else ',')
        if mysql_batch and selected != '\t':
            raise ValueError('--mysql-batch 只适用于 TAB 分隔的 mysql 客户端输出')
        handle.seek(0)
        reader = csv.reader(handle, delimiter=selected, strict=True,
                            quoting=csv.QUOTE_NONE if mysql_batch else csv.QUOTE_MINIMAL)
        header = [name.strip().lstrip('\ufeff') for name in next(reader, [])]
        if len(set(header)) != len(header) or not REQUIRED.issubset(header):
            raise ValueError(f'{path.name}: 缺少必需列或列名重复: {sorted(REQUIRED-set(header))}')
        for values in reader:
            if not values or all(not value.strip() for value in values):
                continue
            if len(values) != len(header):
                raise ValueError(f'{path.name}:{reader.line_num}: 列数不匹配')
            if mysql_batch:
                escapes = {'0': '\0', 'n': '\n', 'r': '\r', 't': '\t', '\\': '\\'}
                values = [re.sub(r'\\([0nrt\\])', lambda m: escapes[m[1]], value) for value in values]
            yield reader.line_num, dict(zip(header, values))


def collect(args, workspace, cleaned_handle=None):
    zone = ZoneInfo(args.timezone)
    start = int(datetime.fromisoformat(args.start).replace(tzinfo=zone).timestamp()) if args.start else None
    end = int(datetime.fromisoformat(args.end).replace(tzinfo=zone).timestamp()) if args.end else None
    if start is not None and end is not None and end <= start:
        raise ValueError('--end 必须晚于 --start（结束日期不包含）')
    groups, profiles = {}, {}
    counts, warnings, by_date, source_stats = Counter(), Counter(), defaultdict(Counter), []
    totals = Counter()
    repricing = defaultdict(Counter)
    seen = sqlite3.connect(workspace / 'seen.sqlite3')
    seen.execute('PRAGMA journal_mode=OFF')
    seen.execute('PRAGMA synchronous=OFF')
    seen.execute('PRAGMA cache_size=-32768')
    seen.execute('CREATE TABLE seen (id TEXT PRIMARY KEY, fingerprint BLOB NOT NULL) WITHOUT ROWID')
    cleaned = csv.writer(cleaned_handle) if cleaned_handle else None
    if cleaned:
        header = ['source', 'line', 'id', 'date', 'model', 'sku', 'quota',
                  'cost_usd', 'input_tokens', 'output_tokens', 'cache_tokens',
                  'reasoning_tokens', 'cache_5m_tokens', 'cache_1h_tokens', 'original_cost_usd']
        if args.settlement_percent is not None:
            header.append('settlement_cost_usd')
        cleaned.writerow(header)
    started = time.monotonic()
    try:
        for path in args.logs:
            stats = Counter()
            for line, row in read_rows(path, args.encoding, args.delimiter, args.mysql_batch):
                counts['read'] += 1
                stats['read'] += 1
                try:
                    if ((args.username and row['username'].strip() != args.username)
                            or (args.group and row['group'].strip() != args.group)):
                        counts['filtered_identity'] += 1
                        stats['filtered_identity'] += 1
                        continue
                    kind = integer(row['type'], 'type')
                    if kind not in (2, 8):
                        counts['filtered_type'] += 1
                        stats['filtered_type'] += 1
                        continue
                    timestamp = integer(row['created_at'], 'created_at')
                    if (start is not None and timestamp < start) or (end is not None and timestamp >= end):
                        counts['filtered_date'] += 1
                        stats['filtered_date'] += 1
                        continue
                    log_id = str(integer(row['id'], 'id'))
                    if log_id == '0':
                        raise ValueError('日志 id 必须大于 0；无法按展示用 id 安全去重')
                    quota = integer(row['quota'], 'quota')
                    other = json.loads(row['other'])
                    if not isinstance(other, dict):
                        raise ValueError('other 必须是 JSON 对象')
                    # Ignore SQL display-only channel_name, but detect changed accounting/metadata.
                    identity = {k: row[k].strip() for k in sorted(REQUIRED - {'other'})}
                    identity.update({k: row.get(k, '').strip() for k in ('user_id', 'request_id', 'is_stream')})
                    identity['other'] = other
                    fingerprint = hashlib.sha256(json.dumps(identity, sort_keys=True, separators=(',', ':'), ensure_ascii=False).encode()).digest()
                    inserted = seen.execute('INSERT OR IGNORE INTO seen VALUES (?, ?)', (log_id, fingerprint)).rowcount
                    if not inserted:
                        previous = seen.execute('SELECT fingerprint FROM seen WHERE id=?', (log_id,)).fetchone()[0]
                        if previous != fingerprint:
                            raise ValueError(f'日志 id={log_id} 重复但内容冲突，请先核对来源')
                        counts['duplicates'] += 1
                        stats['duplicates'] += 1
                        continue
                    if counts['read'] % 20000 == 0:
                        seen.commit()
                    day = datetime.fromtimestamp(timestamp, zone).date().isoformat()
                    counts['unique_selected'] += 1
                    totals['selected_quota'] += quota
                    by_date[day]['unique_selected'] += 1
                    stream = other.get('stream_status') or {}
                    if not isinstance(stream, dict):
                        raise ValueError('stream_status 必须是对象')
                    failed = (stream.get('status') == 'error' or stream.get('response_status') in ('failed', 'incomplete', 'cancelled'))
                    if failed and (args.stream_errors == 'exclude' or (args.stream_errors == 'charged' and quota == 0)):
                        counts['stream_errors_excluded'] += 1
                        stats['stream_errors_excluded'] += 1
                        totals['stream_errors_excluded_quota'] += quota
                        by_date[day]['stream_errors_excluded'] += 1
                        continue
                    tokens = token_breakdown(row, other, args.input_semantics)
                    for name, value in zip(('input', 'output', 'cache', 'reasoning', 'cache_5m', 'cache_1h'), tokens):
                        if value is None:
                            warnings[f'missing_{name}_tokens'] += 1
                    policy = other.get('admin_info', {}).get('request_policy', [])
                    confirmed = stream.get('status') == 'ok' or (bool(policy) and policy[-1].get('decision', {}).get('action') == 'success')
                    if not confirmed:
                        warnings['success_not_explicitly_confirmed'] += 1
                    if failed:
                        warnings['included_stream_errors'] += 1
                        counts['stream_errors_included'] += 1
                        stats['stream_errors_included'] += 1
                        totals['stream_errors_included_quota'] += quota
                        by_date[day]['stream_errors_included'] += 1
                        by_date[day]['stream_errors_included_quota'] += quota
                    usage_path = str(other.get('admin_info', {}).get('usage_billing_path', ''))
                    if 'estimated' in usage_path:
                        warnings['estimated_usage'] += 1
                    if other.get('tool_surcharges'):
                        warnings['tool_surcharges_in_quota'] += 1
                    model = row['model_name'].strip()
                    if not model:
                        raise ValueError('model_name 为空')
                    original_cost = Decimal(quota) / args.quota_per_unit
                    cost_usd, tool_fee = original_cost, Decimal(0)
                    override = args.price_overrides.get(model)
                    if override is not None:
                        cost_usd, tool_fee = repriced_token_cost(tokens, other, override)
                        adjustment = repricing[model]
                        adjustment['calls'] += 1
                        adjustment['original_cost_usd'] += original_cost
                        adjustment['cost_usd'] += cost_usd
                        adjustment['tool_fee_usd'] += tool_fee
                    encoded = str(other.get('expr_b64', ''))
                    expression, prices = linear_prices(encoded)
                    # Include all pricing distinctions; changed rates must never be averaged.
                    profile_key = (row['username'].strip(), row['group'].strip(), model,
                                   str(other.get('matched_tier', 'default')), encoded,
                                   str(other.get('group_ratio', '')), str(other.get('user_group_ratio', '')),
                                   json.dumps(other.get('request_rules', []), sort_keys=True),
                                   tokens[3] is not None)
                    if profile_key not in profiles:
                        profile_id = hashlib.sha256(json.dumps(profile_key).encode()).hexdigest()[:12]
                        profiles[profile_key] = dict(id=profile_id, model=model, tier=profile_key[3],
                            expression=expression, prices=prices, group_ratio=profile_key[5], user_group_ratio=profile_key[6])
                    if prices is None:
                        warnings['unrecognized_unit_prices'] += 1
                    key = (day, profile_key)
                    groups.setdefault(key, Aggregate()).add(quota, tokens, cost_usd, tool_fee)
                    counts['included'] += 1
                    stats['included'] += 1
                    totals['included_quota'] += quota
                    by_date[day]['included'] += 1
                    by_date[day]['included_quota'] += quota
                    by_date[day]['cost_usd'] += cost_usd
                    if cleaned:
                        csv_model = "'" + model if model.startswith(('=', '+', '-', '@', '\t', '\r')) else model
                        csv_source = "'" + path.name if path.name.startswith(('=', '+', '-', '@')) else path.name
                        clean_row = [csv_source, line, log_id, day, csv_model, profiles[profile_key]['id'],
                                     quota, str(cost_usd), *tokens, str(original_cost)]
                        if args.settlement_percent is not None:
                            clean_row.append(str(cost_usd * args.settlement_percent / 100))
                        cleaned.writerow(clean_row)
                    if counts['read'] % 100000 == 0:
                        print(f'已读取 {counts["read"]:,} 行，保留 {counts["included"]:,} 行，耗时 {time.monotonic()-started:.1f}s', file=sys.stderr)
                except (ValueError, TypeError, AttributeError, KeyError, OverflowError) as exc:
                    raise ValueError(f'{path.name}:{line}: {exc}') from exc
            source_stats.append(dict(file=str(path), bytes=path.stat().st_size, counts=dict(stats)))
    finally:
        seen.close()
    if not groups:
        raise ValueError('筛选后没有可出账记录；未生成空账单')
    if totals['selected_quota'] != totals['included_quota'] + totals['stream_errors_excluded_quota']:
        raise ValueError('内部金额对账失败')
    unused_overrides = args.price_overrides.keys() - repricing.keys()
    if unused_overrides:
        raise ValueError(f'指定改价的模型没有匹配记录: {sorted(unused_overrides)}')
    cost_usd = sum(group.cost_usd for group in groups.values())
    adjustment_total = sum(item['cost_usd']-item['original_cost_usd'] for item in repricing.values())
    quota_cost = Decimal(totals['included_quota']) / args.quota_per_unit
    if cost_usd != quota_cost + adjustment_total:
        raise ValueError('改价金额对账失败')
    missing_days = []
    if args.start and args.end:
        day = datetime.fromisoformat(args.start).date()
        end_day = datetime.fromisoformat(args.end).date()
        while day < end_day:
            if day.isoformat() not in by_date:
                missing_days.append(day.isoformat())
            day += timedelta(days=1)
    report = dict(counts=dict(counts), totals=dict(totals), warnings=dict(warnings),
                  dates={k: dict(v) for k, v in sorted(by_date.items())}, missing_dates=missing_days,
                  sources=source_stats, cost_usd=str(cost_usd), quota_cost_usd=str(quota_cost),
                  price_overrides={model: dict(zip(('input', 'output', 'cache'), prices))
                                   for model, prices in args.price_overrides.items()},
                  repricing={model: dict(values) for model, values in repricing.items()},
                  quota_per_unit=str(args.quota_per_unit), timezone=args.timezone,
                  filters=dict(username=args.username, group=args.group, start=args.start, end_exclusive=args.end,
                               stream_errors=args.stream_errors),
                  input_semantics=args.input_semantics,
                  profiles=list(profiles.values()))
    if args.settlement_percent is not None:
        report.update(settlement_percent=str(args.settlement_percent),
                      settlement_ratio=str(args.settlement_percent / 100),
                      settlement_cost_usd=str(cost_usd * args.settlement_percent / 100))
    return groups, profiles, report


def save_with_formula_cache(workbook, path, caches):
    """Cache only formulas created here; Excel/WPS recalculates on opening/editing."""
    workbook.calculation = CalcProperties(calcId=0, fullCalcOnLoad=True)
    raw = path.with_suffix('.uncached.xlsx')
    workbook.save(raw)
    ns = '{http://schemas.openxmlformats.org/spreadsheetml/2006/main}'
    with zipfile.ZipFile(raw) as source, zipfile.ZipFile(path, 'w', zipfile.ZIP_DEFLATED) as target:
        for item in source.infolist():
            data = source.read(item.filename)
            if item.filename in caches:
                root = ET.fromstring(data)
                for cell in root.iter(ns + 'c'):
                    address = cell.get('r')
                    if address not in caches[item.filename]:
                        continue
                    value = caches[item.filename][address]
                    cached = cell.find(ns + 'v')
                    if cached is None:
                        cached = ET.SubElement(cell, ns + 'v')
                    if isinstance(value, str):
                        cell.set('t', 'str')
                    else:
                        cell.attrib.pop('t', None)
                    cached.text = str(value)
                data = ET.tostring(root, encoding='utf-8', xml_declaration=True)
            target.writestr(item, data)
    raw.unlink()


def write_bill(args, groups, profiles, report, path):
    template_values = openpyxl.load_workbook(args.template, data_only=True)
    workbook = openpyxl.load_workbook(args.template)
    if workbook.sheetnames != ['累计账单', '日账单']:
        raise ValueError('模板需要依次包含 累计账单、日账单 两张表')
    for name, headers in [('累计账单', HEADERS), ('日账单', ['统计日期', *HEADERS])]:
        if [c.value for c in workbook[name][1]][:len(headers)] != headers:
            raise ValueError(f'{name} 的表头与 tailin_mass 模板不匹配')
    suppliers = {r[1] for r in template_values['日账单'].iter_rows(min_row=2, values_only=True) if r[1]}
    if not args.supplier and len(suppliers) != 1:
        raise ValueError('模板供应商主体不唯一，请指定 --supplier')
    supplier = args.supplier or next(iter(suppliers))
    null_values = [c.value for row in template_values['日账单'] for c in row if isinstance(c.value, str) and c.value in (r'\N', r'\\N')]
    null = null_values[0] if null_values else r'\N'
    row_styles = {s.title: [copy(c._style) for c in s[2]] for s in workbook}
    for sheet in workbook:
        sheet.delete_rows(2, sheet.max_row)
    profile_counts = Counter((p['model'], p['tier']) for p in profiles.values())
    daily = workbook['日账单']
    cumulative = workbook['累计账单']
    if args.stream_errors != 'exclude':
        daily['G1'] = cumulative['F1'] = '消费调用次数'
    daily_indices = defaultdict(list)
    daily_values = {}
    caches = {'xl/worksheets/sheet1.xml': {}, 'xl/worksheets/sheet2.xml': {}}
    for (day, key), group in sorted(groups.items()):
        profile = profiles[key]
        prices = profile['prices'] or {}
        input_price = prices.get('p')
        if prices.get('ai', input_price) != input_price:
            input_price = None  # Template cannot represent audio at a different price.
        rates = [input_price, prices.get('c'), prices.get('cr', input_price),
                 prices.get('c') if group.tokens[3] is not None else None,
                 prices.get('cc'), prices.get('cc1h')]
        override = args.price_overrides.get(profile['model'])
        if override is not None:
            rates[:3] = override
            rates[3] = override[1] if group.tokens[3] is not None else None
        sku = profile['tier']
        if profile_counts[(profile['model'], profile['tier'])] > 1:
            sku += '-' + profile['id']
        row = [datetime.fromisoformat(day), supplier, profile['model'], args.channel_source or key[1],
               '按输入输出tokens(百万)', sku, group.calls]
        for quantity, rate in zip(group.tokens, rates):
            row += [null if quantity is None else Decimal(quantity)/MILLION, null if rate is None else rate]
        row += [group.cost_usd, 'USD']
        daily.append(row)
        for cell in daily[daily.max_row]:
            if isinstance(cell.value, str):
                cell.data_type = 's'
        daily_indices[key].append(daily.max_row)
        daily_values[daily.max_row] = row
        if override is not None:
            r = daily.max_row
            formula = f'=H{r}*I{r}+J{r}*K{r}+L{r}*M{r}'
            if group.tokens[3] is not None:
                formula += f'+N{r}*O{r}'
            if group.tool_fee_usd:
                # This unchanged source charge is itemized in the companion report.
                formula += f'+{group.tool_fee_usd}'
            cell = daily.cell(r, 20, formula)
            caches['xl/worksheets/sheet2.xml'][cell.coordinate] = group.cost_usd
    sum_columns = {6, 7, 9, 11, 13, 15, 17, 19}
    summary_values = {}
    summary_daily_indices = {}
    for key, indices in sorted(daily_indices.items()):
        first = daily_values[indices[0]][1:]
        cumulative.append(first)
        for cell in cumulative[cumulative.max_row]:
            if isinstance(cell.value, str):
                cell.data_type = 's'
        row_number = cumulative.max_row
        result_values = list(first)
        for col in sum_columns:
            source_col = get_column_letter(col + 1)
            refs = ','.join(f"'日账单'!{source_col}{i}" for i in indices)
            values = [daily_values[i][col] for i in indices]
            if any(isinstance(value, str) for value in values):
                # A partially missing quantity stays unavailable, never an understated total.
                result = null
            else:
                result = sum(values)
            formula = f'=IF(COUNT({refs})={len(indices)},SUM({refs}),"{null}")'
            cell = cumulative.cell(row_number, col, formula)
            caches['xl/worksheets/sheet1.xml'][cell.coordinate] = result
            result_values[col-1] = result
        summary_values[row_number] = result_values
        summary_daily_indices[row_number] = indices
    for sheet, values, offset, cache_key in [(cumulative, summary_values, 0, 'xl/worksheets/sheet1.xml'),
                                            (daily, daily_values, 1, 'xl/worksheets/sheet2.xml')]:
        last_data = sheet.max_row
        total_row = last_data + 1
        sheet.cell(total_row, 1, '合计')
        for col in sum_columns:
            index = col + offset
            letter = get_column_letter(index)
            column_values = [row[index-1] for row in values.values()]
            result = null if any(isinstance(v, str) for v in column_values) else sum(column_values)
            formula = f'=IF(COUNT({letter}2:{letter}{last_data})={last_data-1},SUM({letter}2:{letter}{last_data}),"{null}")'
            cell = sheet.cell(total_row, index, formula)
            caches[cache_key][cell.coordinate] = result
        sheet.cell(total_row, len(HEADERS)+offset, 'USD')
        sheet.freeze_panes = 'D2' if offset else 'C2'
        sheet.auto_filter.ref = f'A1:{get_column_letter(len(HEADERS)+offset)}{last_data}'
        sheet.print_title_rows = '1:1'
        for row in sheet.iter_rows(min_row=2, max_row=total_row):
            for cell in row:
                cell._style = copy(row_styles[sheet.title][cell.column-1])
                if isinstance(cell.value, str) and cell.data_type != 'f':
                    cell.data_type = 's'
                if cell.column == 1 and offset and cell.row <= last_data:
                    cell.number_format = 'yyyymmdd'
                elif cell.column == 6 + offset:
                    cell.number_format = '#,##0'
                elif 7 + offset <= cell.column <= 19 + offset:
                    cell.number_format = '#,##0.000000' if cell.column-offset in (7, 9, 11, 13, 15, 17, 19) else 'General'
                    if cell.column-offset == 19 and args.price_overrides:
                        cell.number_format = '#,##0.0000000'
            sheet.row_dimensions[row[0].row].height = 22
        for cell in sheet[1]:
            cell.alignment = Alignment(horizontal='center', vertical='center', wrap_text=True)
        sheet.row_dimensions[1].height = 34
        for col in range(1, len(HEADERS)+offset+1):
            letter = get_column_letter(col)
            if col == 1 and offset:
                sheet.column_dimensions[letter].width = 13
            elif col >= 6 + offset:
                sheet.column_dimensions[letter].width = max(sheet.column_dimensions[letter].width or 13, 18)
        for cell in sheet[total_row]:
            cell.font = Font(name=cell.font.name, size=cell.font.sz or 11, bold=True)
            cell.fill = PatternFill('solid', fgColor='E8EDF2')
    if args.settlement_percent is not None:
        ratio = args.settlement_percent / 100
        # The single editable input sits outside the filtered table, so sorting
        # cannot move a reference to the control onto itself.
        cumulative['X1'] = '折后比例'
        cumulative['X1']._style = copy(cumulative['S1']._style)
        cumulative['X1'].alignment = Alignment(horizontal='center', vertical='center')
        cumulative['X2'] = ratio
        cumulative['X2'].number_format = '0.00%'
        cumulative['X2'].font = Font(name=cumulative['S2'].font.name, size=11, color='0000FF')
        cumulative['X2'].fill = PatternFill('solid', fgColor='FFF2CC')
        cumulative.column_dimensions['X'].width = 18
        for sheet, values, cost_col, ratio_col, amount_col, cache_key in (
                (daily, daily_values, 20, 22, 23, 'xl/worksheets/sheet2.xml'),
                (cumulative, summary_values, 19, 21, 22, 'xl/worksheets/sheet1.xml')):
            last_data = max(values)
            total_row = last_data + 1
            ratio_letter = get_column_letter(ratio_col)
            amount_letter = get_column_letter(amount_col)
            cost_letter = get_column_letter(cost_col)
            sheet.cell(1, ratio_col, '折后比例')
            sheet.cell(1, amount_col, '折后金额（USD）')
            for col in (ratio_col, amount_col):
                sheet.cell(1, col)._style = copy(sheet.cell(1, cost_col)._style)
            sheet.column_dimensions[ratio_letter].width = 16
            sheet.column_dimensions[amount_letter].width = 26
            for r, row in values.items():
                ratio_cell = sheet.cell(r, ratio_col, "='累计账单'!$X$2")
                caches[cache_key][ratio_cell.coordinate] = ratio
                if sheet == daily:
                    formula = f'={cost_letter}{r}*{ratio_letter}{r}'
                else:
                    refs = ','.join(f"'日账单'!W{i}" for i in summary_daily_indices[r])
                    formula = f'=SUM({refs})'
                amount_cell = sheet.cell(r, amount_col, formula)
                caches[cache_key][amount_cell.coordinate] = row[cost_col-1] * ratio
            ratio_total = sheet.cell(total_row, ratio_col, "='累计账单'!$X$2")
            caches[cache_key][ratio_total.coordinate] = ratio
            amount_total = sheet.cell(total_row, amount_col, f'=SUM({amount_letter}2:{amount_letter}{last_data})')
            caches[cache_key][amount_total.coordinate] = Decimal(report['settlement_cost_usd'])
            for r in range(2, total_row+1):
                for col, number_format in ((ratio_col, '0.00%'), (amount_col, '#,##0.000000000')):
                    cell = sheet.cell(r, col)
                    cell._style = copy(sheet.cell(r, cost_col)._style)
                    cell.number_format = number_format
            sheet.auto_filter.ref = f'A1:{amount_letter}{last_data}'
    # Preserve the original columns; append settlement columns only when requested.
    save_with_formula_cache(workbook, path, caches)
    saved = openpyxl.load_workbook(path, data_only=True)
    expected = Decimal(report['cost_usd'])
    for sheet_name, col in [('累计账单', 19), ('日账单', 20)]:
        actual = Decimal(str(saved[sheet_name].cell(saved[sheet_name].max_row, col).value))
        if abs(actual-expected) > Decimal('0.00000001'):
            raise ValueError(f'{sheet_name} 保存后金额对账失败: {actual} != {expected}')
        if args.settlement_percent is not None:
            # The control X2 is outside the table; table totals still end at max_row.
            amount = saved[sheet_name].cell(saved[sheet_name].max_row, col+3).value
            if abs(Decimal(str(amount))-Decimal(report['settlement_cost_usd'])) > Decimal('0.00000001'):
                raise ValueError(f'{sheet_name} 保存后折后金额对账失败')
    report.update(supplier=supplier, token_unit='million', currency='USD',
                  unit_prices=('指定改价模型按最终结算单价和日志 token 数重算，保留原工具费；其余模型按 quota 汇总'
                               if args.price_overrides else '日志中简单线性表达式的基础单价，仅展示；成本以 quota 为准'),
                  model_names='保留日志 model_name，未推断官方模型映射',
                  notes=['缺少思考明细时输出包含思考；未知数量/单价沿用模板空值标记',
                         '同日同模型不同价格/倍率拆分 SKU；不计算平均单价',
                         '零条日期不代表零消费，文件是否完整需要与数据库核对',
                         '日志 id 去重要求所有输入来自同一个日志数据库'])


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('--template', type=Path, required=True)
    parser.add_argument('--logs', type=Path, nargs='+', required=True)
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--username', default='mrpoola')
    parser.add_argument('--group', default='vertex_gemini')
    parser.add_argument('--start', help='包含的起始日期 YYYY-MM-DD')
    parser.add_argument('--end', help='不包含的结束日期 YYYY-MM-DD')
    parser.add_argument('--timezone', default='Asia/Shanghai')
    parser.add_argument('--quota-per-unit', type=Decimal, default=Decimal(500000))
    parser.add_argument('--price-override', type=parse_price_override, action='append', default=[],
                        metavar='MODEL=INPUT,OUTPUT,CACHE', help='按指定的最终单价重新计费，单位 USD/百万 tokens，可多次指定')
    parser.add_argument('--settlement-percent', type=Decimal,
                        help='整张账单的折后比例百分数，如 185 表示当前费用乘 1.85；追加折后金额列')
    parser.add_argument('--supplier', help='默认读取模板唯一供应商主体')
    parser.add_argument('--channel-source', help='默认使用日志 group')
    parser.add_argument('--input-semantics', choices=['inclusive', 'exclusive'], default='inclusive', help='输入是否包含缓存；Gemini 用 inclusive，Anthropic 原始语义用 exclusive')
    stream_policy = parser.add_mutually_exclusive_group()
    stream_policy.add_argument('--stream-errors', choices=['charged', 'all', 'exclude'], default='charged',
                               help='流式失败处理：charged 仅计入已扣费失败（默认）；all 全部计入；exclude 全部排除')
    stream_policy.add_argument('--include-stream-errors', dest='stream_errors', action='store_const', const='all',
                               help='兼容选项，相当于 --stream-errors all')
    parser.add_argument('--encoding', default='utf-8-sig')
    parser.add_argument('--delimiter', choices=[',', '\t'], help='默认按表头识别 CSV/TSV')
    parser.add_argument('--mysql-batch', action='store_true', help='还原 mysql --batch 输出的反斜杠转义，仅用于 TSV')
    parser.add_argument('--cleaned-csv', type=Path, help='可选，保存保留记录的标准化明细')
    parser.add_argument('--work-dir', type=Path, help='SQLite 临时文件所在目录（需要可用磁盘空间）')
    parser.add_argument('--overwrite', action='store_true')
    args = parser.parse_args(argv)
    args.price_overrides = dict(args.price_override)
    if len(args.price_overrides) != len(args.price_override):
        parser.error('同一模型只能指定一次 --price-override')
    if not args.quota_per_unit.is_finite() or args.quota_per_unit <= 0:
        parser.error('--quota-per-unit 必须为有限正数')
    if args.settlement_percent is not None and (not args.settlement_percent.is_finite() or args.settlement_percent < 0):
        parser.error('--settlement-percent 必须为有限非负百分数')
    if args.output.suffix.lower() != '.xlsx':
        parser.error('--output 必须为 .xlsx')
    for value in (args.start, args.end):
        if value and not re.fullmatch(r'\d{4}-\d{2}-\d{2}', value):
            parser.error('日期格式必须为 YYYY-MM-DD')
    args.template = args.template.resolve()
    args.logs = [p.resolve() for p in args.logs]
    args.output = args.output.resolve()
    report_path = args.output.with_suffix('.report.json')
    targets = [args.output, report_path]
    if args.cleaned_csv:
        args.cleaned_csv = args.cleaned_csv.resolve()
        targets.append(args.cleaned_csv)
    if len(set(targets)) != len(targets):
        parser.error('输出路径不能相同')
    for target in targets:
        if target in [args.template, *args.logs]:
            parser.error('输出路径不能覆盖输入文件')
        if target.exists() and not args.overwrite:
            parser.error(f'输出已存在: {target}；确认需要替换时使用 --overwrite')
        target.parent.mkdir(parents=True, exist_ok=True)
    csv.field_size_limit(32 * 1024 * 1024)
    try:
        with tempfile.TemporaryDirectory(prefix='newapi-bill-', dir=args.work_dir) as temp:
            work = Path(temp)
            clean_path = work / 'cleaned.csv'
            if args.cleaned_csv:
                with clean_path.open('w', encoding='utf-8-sig', newline='') as handle:
                    groups, profiles, report = collect(args, work, handle)
            else:
                groups, profiles, report = collect(args, work)
            bill_path = work / 'bill.xlsx'
            write_bill(args, groups, profiles, report, bill_path)
            report_text = json.dumps(report, ensure_ascii=False, indent=2, default=str) + '\n'
            # All validation is complete before publishing any outputs.
            shutil.copyfile(bill_path, args.output)
            report_path.write_text(report_text, encoding='utf-8')
            if args.cleaned_csv:
                shutil.copyfile(clean_path, args.cleaned_csv)
        print(json.dumps(dict(output=str(args.output), report=str(report_path), counts=report['counts'],
                              cost_usd=report['cost_usd'], settlement_cost_usd=report.get('settlement_cost_usd'),
                              missing_dates=report['missing_dates']), ensure_ascii=False, indent=2))
        return 0
    except (ValueError, OSError, csv.Error, sqlite3.Error, InvalidOperation) as exc:
        print(f'出账失败: {exc}', file=sys.stderr)
        return 1


if __name__ == '__main__':
    raise SystemExit(main())
