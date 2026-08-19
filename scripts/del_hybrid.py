# 删除 signal.go 中 HYBRID_MODE 块 (1-indexed 1027..1059)
path = "signal/signal.go"
with open(path, encoding="utf-8") as f:
    lines = f.read().split("\n")
# 0-indexed: 1026..1058 (含)
del lines[1026:1059]
with open(path, "w", encoding="utf-8") as f:
    f.write("\n".join(lines))
print("done, total lines:", len(lines))
