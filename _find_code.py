import json
with open(r'C:\Users\A\Desktop\20260929_090724_db2f69-20260929.json', 'r', encoding='utf-8') as f:
    data = json.load(f)
msgs = data['messages']

# 找 tool_calls 里含回测关键词的
for i, m in enumerate(msgs):
    tc = m.get('tool_calls', '')
    if not tc:
        continue
    tcs = str(tc)
    if any(k in tcs for k in ['三臂', '纯空', 'win_mult', 'run_case', 'backtest_12', '12窗']):
        print(f'[{i}] tool_calls: {tcs[:3000]}')
        print()
