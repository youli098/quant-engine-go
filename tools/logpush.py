"""把 Windows 的 engine.log 实时推到 Kali 的日志站
用法: python logpush.py --url http://192.168.31.252:18765 --token <REDACTED>
特性: 只推增量、断线重试、先补最近 800 行做基线、1.5s 一批
"""
import argparse, json, os, time, urllib.request

ap = argparse.ArgumentParser()
ap.add_argument('--url', default='http://192.168.31.252:18765')
ap.add_argument('--token', default=os.environ.get('LOGSITE_TOKEN', ''))
ap.add_argument('--log', default='C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/engine.log')
ap.add_argument('--backfill', type=int, default=800)
a = ap.parse_args()

URL = a.url.rstrip('/') + '/ingest'


def post(lines):
    body = json.dumps({'lines': lines}, ensure_ascii=False).encode('utf-8')
    req = urllib.request.Request(URL, data=body, method='POST',
                                 headers={'Content-Type': 'application/json', 'X-Token': a.token})
    # 明确不走代理(localhost/LAN)
    op = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    with op.open(req, timeout=8) as r:
        return json.loads(r.read().decode('utf-8'))


def main():
    pos = None
    print('logpush 启动 → %s (backfill=%d)' % (URL, a.backfill), flush=True)
    while True:
        try:
            if not os.path.exists(a.log):
                time.sleep(2); continue
            size = os.path.getsize(a.log)
            if pos is None:                      # 首次: 只补尾部
                with open(a.log, 'r', encoding='utf-8', errors='replace') as f:
                    f.seek(max(0, size - 800_000))
                    lines = f.read().splitlines()[-a.backfill:]
                if lines:
                    r = post(lines)
                    print('基线推送 %d 行 → seq=%s' % (len(lines), r.get('seq')), flush=True)
                pos = size
                continue
            if size < pos:                        # 日志被截断/轮转
                pos = 0
            if size == pos:
                time.sleep(1.5); continue
            with open(a.log, 'r', encoding='utf-8', errors='replace') as f:
                f.seek(pos)
                chunk = f.read()
                pos = f.tell()
            lines = [l for l in chunk.splitlines() if l.strip()]
            if lines:
                r = post(lines)
                if not r.get('ok'):
                    print('推送被拒: %r' % (r,), flush=True)
        except Exception as e:
            print('[重试] %r' % (e,), flush=True)
            time.sleep(3)


if __name__ == '__main__':
    main()