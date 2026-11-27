#!/usr/bin/env bash
# 按本次提供的三个文件重新生成账单，默认计入已扣费的流式失败。
# gemini-4-carbon 按输入 2 / 输出 10 / 缓存 0.1 USD/百万 tokens 结算。
# 整张账单的折后比例为 185%，即当前金额乘 1.85。
# 只替换本目录下的生成结果。
# 安装依赖：python3 -m pip install 'openpyxl>=3.1,<4'
set -euo pipefail
bill_program_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
bill_log_dir='/Users/linyous/Library/Containers/com.tencent.xinWeChat/Data/Documents/xwechat_files/wxid_lz0xtim5hdpd22_80e8/msg/file/2026-11'
"${PYTHON_BIN:-python3}" "$bill_program_dir/build_bill.py" \
  --template '/Users/linyous/Downloads/tailin_mass_20261019_20261031.xlsx' \
  --logs "$bill_log_dir/mrpoola_vertex_gemini.csv" "$bill_log_dir/mrpoola_vertex_gemini_2026-11-21(1).csv" \
  --output "$bill_program_dir/mrpoola_vertex_gemini_20261115_20261121.xlsx" \
  --username mrpoola --group vertex_gemini \
  --price-override 'gemini-4-carbon=2,10,0.1' \
  --settlement-percent 185 \
  --start 2026-11-15 --end 2026-11-22 --overwrite "$@"
