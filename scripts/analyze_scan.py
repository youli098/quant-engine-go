import json

with open('scripts/ml_v6_results/scan_418_results.json', 'r', encoding='utf-8') as f:
    d = json.load(f)

all_data = d.get('all', d)

# PF distribution
pfs = [(sym, info['pf'], info.get('trades', 0), info.get('win_rate', 0), info.get('daily', 0)) 
       for sym, info in all_data.items() if info.get('trades', 0) >= 10]
pfs.sort(key=lambda x: x[1], reverse=True)

print(f'Total coins with >=10 trades: {len(pfs)}')
print(f'PF>1.5: {sum(1 for _,p,_,_,_ in pfs if p > 1.5)}')
print(f'PF>1.4: {sum(1 for _,p,_,_,_ in pfs if p > 1.4)}')
print(f'PF>1.2: {sum(1 for _,p,_,_,_ in pfs if p > 1.2)}')
print(f'PF>1.0: {sum(1 for _,p,_,_,_ in pfs if p > 1.0)}')
print(f'PF<1.0: {sum(1 for _,p,_,_,_ in pfs if p < 1.0)}')

print(f'\nTop 15:')
for sym, pf, n, wr, daily in pfs[:15]:
    print(f'  {sym:25s} pf={pf:.3f} wr={wr:.1f}% trades={n} daily={daily:.1f}')

print(f'\nBottom 10:')
for sym, pf, n, wr, daily in pfs[-10:]:
    print(f'  {sym:25s} pf={pf:.3f} wr={wr:.1f}% trades={n} daily={daily:.1f}')

# Daily pnl distribution
daily_pnl = [info.get('avg_pnl', 0) for _, info in all_data.items() if info.get('trades', 0) >= 10]
print(f'\nAvg pnl per trade distribution:')
print(f'  Mean: {sum(daily_pnl)/len(daily_pnl):.3f}')
print(f'  Max: {max(daily_pnl):.3f}')
print(f'  Min: {min(daily_pnl):.3f}')
print(f'  >0: {sum(1 for p in daily_pnl if p > 0)}/{len(daily_pnl)}')
