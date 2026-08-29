import pickle, json, os, sys
sys.stdout.reconfigure(encoding='utf-8')

# Check v8 results
print("=== v8 Results ===")
v8_dir = 'scripts/ml_v8_results'
for f in os.listdir(v8_dir):
    path = os.path.join(v8_dir, f)
    if f.endswith('.pkl'):
        with open(path, 'rb') as fp:
            d = pickle.load(fp)
        if isinstance(d, dict):
            print(f"\n{f}: {len(d)} entries")
            for k in list(d.keys())[:3]:
                print(f"  {k}: {d[k]}")
        elif isinstance(d, list):
            print(f"\n{f}: {len(d)} items")
            if d:
                print(f"  [0]: {d[0]}")
    elif f.endswith('.json'):
        with open(path, 'r') as fp:
            d = json.load(fp)
        print(f"\n{f}:")
        print(json.dumps(d, indent=2)[:500])

# Check v9 results
print("\n\n=== v9 Results ===")
v9_dir = 'scripts/ml_v9_results'
for f in os.listdir(v9_dir):
    path = os.path.join(v9_dir, f)
    if f.endswith('.pkl'):
        with open(path, 'rb') as fp:
            d = pickle.load(fp)
        if isinstance(d, dict):
            print(f"\n{f}: {len(d)} entries")
            for k in list(d.keys())[:3]:
                print(f"  {k}: {d[k]}")
        elif isinstance(d, list):
            print(f"\n{f}: {len(d)} items")
            if d:
                print(f"  [0]: {d[0]}")
    elif f.endswith('.json'):
        with open(path, 'r') as fp:
            d = json.load(fp)
        print(f"\n{f}:")
        print(json.dumps(d, indent=2)[:500])
