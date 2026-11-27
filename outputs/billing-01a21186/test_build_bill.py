import base64
import argparse
import csv
import io
import json
import tempfile
import unittest
from decimal import Decimal
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path

import openpyxl

from build_bill import HEADERS, linear_prices, main, parse_price_override, token_breakdown


class BillingTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.template = self.root / 'template.xlsx'
        book = openpyxl.Workbook()
        book.active.title = '累计账单'
        book.active.append(HEADERS)
        book.active.append(['Supplier', 'old-model', 'old', 'tokens', 'default', 1] + [0] * 13 + ['USD'])
        daily = book.create_sheet('日账单')
        daily.append(['统计日期', *HEADERS])
        daily.append([20261019, 'Supplier', 'old-model', 'old', 'tokens', 'default', 1] + [r'\N'] * 12 + [0, 'USD'])
        book.save(self.template)

    def row(self, log_id, **overrides):
        other = dict(cache_tokens=400, billing_mode='tiered_expr', matched_tier='base',
                     expr_b64=base64.b64encode(b'tier("base", p * 4 + c * 20 + cr * 0.2)').decode(),
                     stream_status=dict(status='ok'), group_ratio=1, user_group_ratio=-1)
        row = dict(id=str(log_id), created_at='1795190400', type='8', username='mrpoola',
                   model_name='gemini-example', quota='500001', prompt_tokens='1000',
                   completion_tokens='200', group='vertex_gemini', other=json.dumps(other))
        row.update(overrides)
        return row

    def csv(self, name, rows, delimiter=','):
        path = self.root / name
        with path.open('w', encoding='utf-8-sig', newline='') as f:
            writer = csv.DictWriter(f, fieldnames=list(rows[0]), delimiter=delimiter)
            writer.writeheader()
            writer.writerows(rows)
        return path

    def run_bill(self, paths, *extra):
        output = self.root / 'bill.xlsx'
        with redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()) as errors:
            result = main(['--template', str(self.template), '--logs', *map(str, paths),
                           '--output', str(output), '--start', '2026-11-21',
                           '--end', '2026-11-22', *extra])
        return result, output, errors.getvalue()

    def test_overlap_failure_free_request_and_day_boundaries(self):
        good = self.row(1)
        free = self.row(2, quota='0', created_at='1795276799')
        failed = self.row(3, other=json.dumps({'cache_tokens': 400, 'stream_status': {'status': 'error'}}))
        source = self.csv('one.csv', [good, free, failed,
                           self.row(4, created_at='1795276800'), self.row(5, created_at='1795190399'),
                           self.row(6, type='6'), self.row(7, username='different')])
        overlap = self.csv('two.tsv', [good, failed], '\t')
        result, output, errors = self.run_bill([source, overlap], '--stream-errors', 'exclude')
        self.assertEqual(result, 0, errors)
        report = json.loads(output.with_suffix('.report.json').read_text())
        self.assertEqual(report['counts']['included'], 2)
        self.assertEqual(report['counts']['duplicates'], 2)
        self.assertEqual(report['counts']['stream_errors_excluded'], 1)
        self.assertEqual(report['counts']['filtered_date'], 2)
        self.assertEqual(report['cost_usd'], '1.000002')
        book = openpyxl.load_workbook(output, data_only=True)
        self.assertEqual(book.sheetnames, ['累计账单', '日账单'])
        self.assertEqual(book['日账单']['H2'].value, 0.0012)
        self.assertEqual(book['日账单']['L2'].value, 0.0008)
        self.assertEqual(book['日账单']['N2'].value, r'\N')
        self.assertEqual(book['累计账单']['S3'].value, 1.000002)
        formulas = openpyxl.load_workbook(output, data_only=False)
        self.assertTrue(formulas['累计账单']['S2'].value.startswith('=IF(COUNT('))

    def test_conflicting_duplicate_aborts_without_bill(self):
        source = self.csv('bad.csv', [self.row(1), self.row(1, quota='999')])
        result, output, errors = self.run_bill([source])
        self.assertEqual(result, 1)
        self.assertIn('内容冲突', errors)
        self.assertFalse(output.exists())

    def test_malformed_money_and_json_do_not_silently_drop(self):
        for changes in ({'quota': '-1'}, {'quota': 'NaN'}, {'other': '{broken'}):
            with self.subTest(changes=changes):
                source = self.csv('invalid.csv', [self.row(1, **changes)])
                result, output, _ = self.run_bill([source])
                self.assertEqual(result, 1)
                self.assertFalse(output.exists())

    def test_rate_changes_and_unknown_rates_remain_separate(self):
        a = self.row(1)
        metadata = json.loads(a['other'])
        metadata['expr_b64'] = base64.b64encode(b'tier("base", p * 8 + c * 40 + cr * 0.4)').decode()
        b = self.row(2, other=json.dumps(metadata))
        metadata['expr_b64'] = base64.b64encode(b'tier("base", max(p, 1) * 4)').decode()
        c = self.row(3, other=json.dumps(metadata))
        source = self.csv('rates.csv', [a, b, c])
        result, output, errors = self.run_bill([source])
        self.assertEqual(result, 0, errors)
        daily = openpyxl.load_workbook(output, data_only=True)['日账单']
        self.assertEqual(daily.max_row, 5)
        self.assertEqual(len({daily.cell(r, 6).value for r in range(2, 5)}), 3)
        self.assertEqual({daily.cell(r, 9).value for r in range(2, 5)}, {4, 8, r'\N'})
        self.assertEqual(daily['T5'].value, 3.000006)

    def test_charged_failed_streams_are_included_by_default(self):
        failure = json.dumps({'cache_tokens': 400, 'stream_status': {'status': 'error'}})
        source = self.csv('failure.csv', [self.row(1, other=failure), self.row(2, quota='0', other=failure)])
        result, output, errors = self.run_bill([source])
        self.assertEqual(result, 0, errors)
        self.assertEqual(openpyxl.load_workbook(output, data_only=True)['日账单']['G1'].value, '消费调用次数')
        report = json.loads(output.with_suffix('.report.json').read_text())
        self.assertEqual(report['filters']['stream_errors'], 'charged')
        self.assertEqual(report['counts']['included'], 1)
        self.assertEqual(report['counts']['stream_errors_included'], 1)
        self.assertEqual(report['counts']['stream_errors_excluded'], 1)
        self.assertEqual(report['totals']['stream_errors_included_quota'], 500001)
        self.assertEqual(report['cost_usd'], '1.000002')
        for flags in (['--stream-errors', 'all'], ['--include-stream-errors']):
            with self.subTest(flags=flags):
                result, output, errors = self.run_bill([source], *flags, '--overwrite')
                self.assertEqual(result, 0, errors)
                report = json.loads(output.with_suffix('.report.json').read_text())
                self.assertEqual(report['counts']['included'], 2)
                self.assertEqual(report['cost_usd'], '1.000002')

    def test_formula_like_source_is_literal(self):
        source = self.csv('unsafe.csv', [self.row(1, model_name='=1+1')])
        result, output, errors = self.run_bill([source])
        self.assertEqual(result, 0, errors)
        book = openpyxl.load_workbook(output)
        self.assertEqual(book['日账单']['C2'].data_type, 's')
        self.assertEqual(book['累计账单']['B2'].data_type, 's')

    def test_mysql_batch_escapes(self):
        row = self.row(1, model_name='gemini-"quoted"')
        metadata = json.loads(row['other'])
        metadata['extra'] = 'line\nwith\ttab and \\ backslash'
        row['other'] = json.dumps(metadata)
        source = self.root / 'mysql.tsv'
        escaped = [v.replace('\\', '\\\\').replace('\t', '\\t').replace('\n', '\\n') for v in row.values()]
        source.write_text('\t'.join(row) + '\n' + '\t'.join(escaped) + '\n')
        result, output, errors = self.run_bill([source], '--mysql-batch')
        self.assertEqual(result, 0, errors)
        self.assertEqual(openpyxl.load_workbook(output, data_only=True)['日账单']['C2'].value, row['model_name'])

    def test_missing_and_known_reasoning_do_not_mix(self):
        first = self.row(1)
        metadata = json.loads(first['other'])
        metadata['reasoning_tokens'] = 50
        source = self.csv('reasoning.csv', [first, self.row(2, other=json.dumps(metadata))])
        result, output, errors = self.run_bill([source])
        self.assertEqual(result, 0, errors)
        daily = openpyxl.load_workbook(output, data_only=True)['日账单']
        self.assertEqual(daily.max_row, 4)
        self.assertEqual({daily['J2'].value, daily['J3'].value}, {0.0002, 0.00015})
        self.assertEqual({daily['N2'].value, daily['N3'].value}, {r'\N', 0.00005})

    def test_token_semantics_missing_zero_and_reasoning(self):
        row = self.row(1)
        other = dict(cache_tokens=400, reasoning_tokens=50, cache_creation_tokens_5m=100,
                     cache_creation_tokens_1h=50, cache_write_tokens=150)
        self.assertEqual(token_breakdown(row, other, 'inclusive'), [450, 150, 400, 50, 100, 50])
        self.assertEqual(token_breakdown(row, other, 'exclusive')[0], 1000)
        self.assertEqual(token_breakdown(row, {'cache_tokens': 0}, 'inclusive')[0], 1000)
        self.assertIsNone(token_breakdown(row, {}, 'inclusive')[0])
        with self.assertRaises(ValueError):
            token_breakdown(row, {'cache_tokens': 1001}, 'inclusive')
        expression, rates = linear_prices(base64.b64encode(b'tier("free", p * 0 + c * 0)').decode())
        self.assertEqual(rates['p'], 0)

    def test_price_override_reprices_tokens_preserves_tools_and_other_models(self):
        first = self.row(1)
        other = json.loads(first['other'])
        other['tool_surcharges'] = [{'name': 'google_search', 'count': 18, 'price': 14}]
        first['other'] = json.dumps(other)
        failed_metadata = json.loads(self.row(2)['other'])
        failed_metadata['stream_status'] = {'status': 'error'}
        failed = self.row(2, other=json.dumps(failed_metadata))
        unaffected = self.row(3, model_name='different-model')
        source = self.csv('prices.csv', [first, failed, unaffected])
        overlap = self.csv('overlap.csv', [first])
        cleaned = self.root / 'cleaned.csv'
        result, output, errors = self.run_bill([source, overlap], '--price-override',
                         'gemini-example=2,10,0.1', '--cleaned-csv', str(cleaned), '--settlement-percent', '185')
        self.assertEqual(result, 0, errors)
        report = json.loads(output.with_suffix('.report.json').read_text())
        self.assertEqual(report['cost_usd'], '1.258482')
        self.assertEqual(Decimal(report['settlement_cost_usd']), Decimal('2.3281917'))
        self.assertEqual(report['quota_cost_usd'], '3.000006')
        self.assertEqual(report['counts']['duplicates'], 1)
        self.assertEqual(report['counts']['stream_errors_included'], 1)
        self.assertEqual(report['repricing']['gemini-example']['tool_fee_usd'], '0.252')
        self.assertEqual(report['repricing']['gemini-example']['original_cost_usd'], '2.000004')
        w = openpyxl.load_workbook(output, data_only=True)
        rows = {row[2]: row for row in w['日账单'].iter_rows(min_row=2,max_row=3,values_only=True)}
        self.assertEqual([rows['gemini-example'][i] for i in (8,10,12,19)], [2,10,0.1,0.25848])
        self.assertEqual(rows['different-model'][19], 1.000002)
        with cleaned.open(encoding='utf-8-sig',newline='') as f:
            lines = list(csv.DictReader(f))
        self.assertEqual(lines[0]['cost_usd'], '0.25524')
        self.assertEqual(lines[0]['original_cost_usd'], '1.000002')
        self.assertEqual(lines[0]['settlement_cost_usd'], '0.472194')
        formula_book = openpyxl.load_workbook(output, data_only=False)
        self.assertEqual(formula_book['日账单']['T3'].value, '=H3*I3+J3*K3+L3*M3+0.252')

    def test_price_override_requires_valid_rates_and_complete_usage(self):
        for value in ('m=-1,10,0.1', 'm=NaN,10,0.1', 'm=2,Infinity,0.1', 'm=2,10', '=2,10,0.1'):
            with self.subTest(value=value), self.assertRaises(argparse.ArgumentTypeError):
                parse_price_override(value)
        source = self.csv('missing.csv', [self.row(1, other='{}')])
        result, output, errors = self.run_bill([source], '--price-override', 'gemini-example=2,10,0.1')
        self.assertEqual(result, 1)
        self.assertIn('完整的输入和缓存数量', errors)
        self.assertFalse(output.exists())
        source = self.csv('free.csv', [self.row(1)])
        result, output, errors = self.run_bill([source], '--price-override', 'gemini-example=0,0,0')
        self.assertEqual(result, 0, errors)
        self.assertEqual(json.loads(output.with_suffix('.report.json').read_text())['cost_usd'], '0')

    def test_settlement_percentage_preserves_base_and_updates_both_sheets(self):
        source = self.csv('ratio.csv', [self.row(1)])
        for percent, expected in [('185', '1.8500037'), ('18.5', '0.18500037'), ('100', '1.000002'), ('0', '0')]:
            with self.subTest(percent=percent):
                result, output, errors = self.run_bill([source], '--settlement-percent', percent, '--overwrite')
                self.assertEqual(result, 0, errors)
                report = json.loads(output.with_suffix('.report.json').read_text())
                self.assertEqual(report['cost_usd'], '1.000002')
                self.assertEqual(float(report['settlement_cost_usd']), float(expected))
                book = openpyxl.load_workbook(output, data_only=True)
                self.assertEqual(book['累计账单']['S3'].value, 1.000002)
                self.assertEqual(book['日账单']['T3'].value, 1.000002)
                self.assertEqual(book['累计账单']['V3'].value, float(expected))
                self.assertEqual(book['日账单']['W3'].value, float(expected))
                self.assertEqual(book['累计账单']['X2'].value, float(percent)/100)
                formulas = openpyxl.load_workbook(output, data_only=False)
                self.assertEqual(formulas['日账单']['V2'].value, "='累计账单'!$X$2")
                self.assertEqual(formulas['累计账单']['U2'].value, "='累计账单'!$X$2")
                self.assertEqual(formulas['日账单']['W2'].value, '=T2*V2')
        for invalid in ('-1', 'NaN', 'Infinity'):
            with self.subTest(invalid=invalid), self.assertRaises(SystemExit):
                self.run_bill([source], '--settlement-percent', invalid)


if __name__ == '__main__':
    unittest.main()
