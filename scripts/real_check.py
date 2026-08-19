import json,hmac,base64,hashlib,datetime,urllib.request,os,collections,sys
os.chdir(os.path.join(os.path.dirname(os.path.abspath(__file__)),'..'))
c=json.load(open('config.json',encoding='utf-8'))
k=c['okx_real']
PROXY=c.get('proxy')
opener=urllib.request.build_opener(urllib.request.ProxyHandler({'http':PROXY,'https':PROXY})) if PROXY else urllib.request.build_opener()
def req(path):
    ts=datetime.datetime.utcnow().isoformat('T','milliseconds')+'Z'
    msg=ts+'GET'+path
    sign=base64.b64encode(hmac.new(k['secret_key'].encode(),msg.encode(),hashlib.sha256).digest()).decode()
    r=urllib.request.Request('https://www.okx.com'+path,headers={
      'OK-ACCESS-KEY':k['api_key'],'OK-ACCESS-SIGN':sign,'OK-ACCESS-TIMESTAMP':ts,
      'OK-ACCESS-PASSPHRASE':k['passphrase'],'Content-Type':'application/json',
      'User-Agent':'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/120.0 Safari/537.36'})
    return json.loads(opener.open(r,timeout=25).read())

bal=req('/api/v5/account/balance')
if bal['code']!='0':
    print('BAL ERR',bal); sys.exit(1)
d=bal['data'][0]
print('=== 实盘账户 ===')
print('totalEq(全币种): ',d['totalEq'])
for u in d['details']:
    if u['ccy']=='USDT':
        print('USDT eq=%s avail=%s frozen=%s'%(u['eq'],u.get('availEq') or u.get('availBal'),u.get('frozenBal')))

pos=req('/api/v5/account/positions?instType=SWAP')
live=[p for p in pos['data'] if float(p['pos'] or 0)!=0]
print('\n=== 持仓 %d ==='%len(live))
for p in live:
    print("%-20s %-5s pos=%8s avgPx=%12s last=%12s upl=%8s ratio=%8s margin=%8s lev=%s"%(
        p['instId'],p['posSide'],p['pos'],p['avgPx'],p['last'],p['upl'],p['uplRatio'],p.get('margin','-'),p['lever']))

bills=req('/api/v5/account/bills-archive?instType=SWAP&limit=100')
if bills['code']!='0' or not bills['data']:
    bills=req('/api/v5/account/bills?instType=SWAP&limit=100')
print('\n=== bills 条数 %d ==='%len(bills['data']))
tot=fee=funding=0.0
per=collections.defaultdict(float); percnt=collections.Counter()
rows=[]
for b in bills['data']:
    pnl=float(b['pnl'] or 0); f=float(b['fee'] or 0)
    ts=datetime.datetime.fromtimestamp(int(b['ts'])/1000).strftime('%m-%d %H:%M:%S')
    tot+=pnl; fee+=f
    if b['type']=='8': funding+=f
    per[b['instId']]+=pnl+f
    if b['subType'] in ('2','3','4','5'): percnt[b['instId']]+=1
    rows.append((ts,b['instId'],b['type'],b['subType'],pnl,f,b['bal'],b.get('sz','')))
print('sum pnl=%.4f  sum fee=%.4f  net=%.4f  (其中资金费=%.4f)'%(tot,fee,tot+fee,funding))
print('\n时间               币种                 typ sub      pnl      fee      余额')
for r in rows:
    print("%s  %-20s %3s %3s %8.4f %8.4f  %s"%(r[0],r[1],r[2],r[3],r[4],r[5],r[6]))
print('\n=== 按币种净盈亏(pnl+fee) ===')
for s,v in sorted(per.items(),key=lambda x:x[1]):
    print("%-20s %8.4f  平仓次数=%d"%(s,v,percnt[s]))
