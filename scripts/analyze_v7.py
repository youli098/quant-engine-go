import json

# Load v7 backtest
with open('scripts/ml_v7_results/backtest_v7_results.json', 'r', encoding='utf-8') as f:
    v7 = json.load(f)

coins = v7.get('pf14_coins', [])

# Separate buy/sell performance
print("=== v7 Multi-Model Analysis ===")
print(f"Config: {v7['config']}")
print(f"PF14 coins: {v7['pf14_count']}\n")

# Buy/Sell split
buy_coins = [c for c in coins if c.get('buy_trades', 0) >= 3]
sell_coins = [c for c in coins if c.get('sell_trades', 0) >= 3]
print(f"Coins with >=3 buy trades: {len(buy_coins)}")
print(f"Coins with >=3 sell trades: {len(sell_coins)}")

# Buy PF stats
if buy_coins:
    buy_pfs = [c['buy_pf'] for c in buy_coins if c.get('buy_pf', 0) < 900]
    print(f"\nBuy PF (valid): {len(buy_pfs)} coins")
    if buy_pfs:
        print(f"  Mean: {sum(buy_pfs)/len(buy_pfs):.2f}")
        print(f"  >1.0: {sum(1 for p in buy_pfs if p > 1.0)}")
        print(f"  >1.4: {sum(1 for p in buy_pfs if p > 1.4)}")

# Sell PF stats
if sell_coins:
    sell_pfs = [c['sell_pf'] for c in sell_coins if c.get('sell_pf', 0) < 900]
    print(f"\nSell PF (valid): {len(sell_pfs)} coins")
    if sell_pfs:
        print(f"  Mean: {sum(sell_pfs)/len(sell_pfs):.2f}")
        print(f"  >1.0: {sum(1 for p in sell_pfs if p > 1.0)}")
        print(f"  >1.4: {sum(1 for p in sell_pfs if p > 1.4)}")

# Top coins by total PF with sufficient volume
print(f"\nTop 10 coins (with >=5 total trades):")
voluminous = [c for c in coins if c.get('trades', 0) >= 5]
voluminous.sort(key=lambda x: x['pf'], reverse=True)
for c in voluminous[:10]:
    bp = c.get('buy_pf', 0)
    sp = c.get('sell_pf', 0)
    bp_str = f"{bp:.1f}" if bp < 900 else "N/A"
    sp_str = f"{sp:.1f}" if sp < 900 else "N/A"
    print(f"  {c['symbol']:25s} PF={c['pf']:6.2f} WR={c['wr']:5.1f}% T={c['trades']:3d} buy={bp_str}({c.get('buy_trades',0)}) sell={sp_str}({c.get('sell_trades',0)})")

# Small sample warning
tiny = [c for c in coins if c.get('trades', 0) < 8]
print(f"\n⚠️  Coins with <8 trades (small sample/luck): {len(tiny)}/{len(coins)}")
print(f"    These top 'PF=32/24' results are from 4-6 trades = unreliable")
