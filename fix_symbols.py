import re

with open('main.go', 'r') as f:
    content = f.read()

# Replace the handleSymbolsContract function
old = '''func handleSymbolsContract(w http.ResponseWriter, r *http.Request) {
	// [2026-08-26 修复] 之前返回OKX全量live合约(分页修复后达5560个),
	// 前端用它替换autoTrade.symbols -> UpdateSymbols(5560) -> WS订阅5560 -> 前端卡死
	// 应返回引擎实际扫描池(白名单, 278个PF>=1.4), 而非OKX全量
	syms := eng.GetSymbols()
	if len(syms) == 0 {
		// 兜底: 引擎未就绪时返回白名单配置
		if cfg != nil {
			syms = cfg.Symbols
		}
	}
	writeJSON(w, map[string]interface{}{\"symbols\": syms})
}'''

new = '''func handleSymbolsContract(w http.ResponseWriter, r *http.Request) {
	// [2026-08-26 修复] 之前返回OKX全量live合约(分页修复后达5560个),
	// 前端用它替换autoTrade.symbols -> UpdateSymbols(5560) -> WS订阅5560 -> 前端卡死
	// 应返回引擎实际扫描池(白名单, 278个PF>=1.4), 而非OKX全量
	syms := eng.GetSymbols()
	if len(syms) == 0 {
		// 兜底: 引擎未就绪时返回模型筛选的PF>=1.4币种
		syms = loadModelPf14Symbols()
		if len(syms) == 0 && cfg != nil {
			syms = cfg.Symbols
		}
	}
	writeJSON(w, map[string]interface{}{\"symbols\": syms})
}'''

if old in content:
    content = content.replace(old, new)
    with open('main.go', 'w') as f:
        f.write(content)
    print("Replaced successfully")
else:
    print("Pattern not found")
