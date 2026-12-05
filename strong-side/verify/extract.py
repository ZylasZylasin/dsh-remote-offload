#!/usr/bin/env python3
"""从强机源码里抽出平台无关的函数，拼成可在 Linux 上跑的断言测试。

手工复制函数是这次回归里最容易出问题的一环：源码改了、副本没改，
测试全绿但线上照样炸。这里直接从 src/*.go 抠出函数原文，
保证测的就是真实实现。
"""
import os
import re
import sys

SRC = os.environ.get("DSH_REMOTE_SRC") or os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "src")

# (文件, 需要抽取的顶层标识符)
WANT = [
    ("config.go", ["sanitizeSegment", "withinRoot", "withinRootFast", "pathWithin", "realPath",
                   "looksAbsWin", "isVolumeRoot", "validWorkspaceRoot", "reservedNames"]),
    ("api.go", ["validJobID", "clientIP", "badZipEntry", "hasDotDot"]),
    ("build_prepare.go", ["escapePropsValue", "escapePropsPath"]),
    ("discovery.go", ["sigDomainBeacon", "sigDomainVerify"]),
    ("jobs.go", ["absPathRe", "quotedRe", "dotDotRe", "bareDotDotRe", "winVarRe", "psVarRe",
                 "badArtifactGlob", "findEscapingPath", "expandEnvRefs"]),
    ("build.go", ["globToRegexp", "globBaseDir"]),
    ("provision.go", ["psQuote", "nowMillis"]),
    ("trust.go", ["normalizeCmd", "trustKey"]),
]


def read(path):
    with open(path, encoding="utf-8") as f:
        return f.read().split("\n")


def group_range(lines, i):
    """如果第 i 行属于一个 var ( ... ) 分组，返回这个分组的 (起, 止)；否则 None。"""
    start = None
    for j in range(i, -1, -1):
        s = lines[j]
        if re.match(r"^(var|const) \(", s):
            start = j
            break
        # 遇到顶格的另一种声明说明已经跨出分组
        if j < i and re.match(r"^(func|type|var|const|import)\b", s):
            return None
    if start is None:
        return None
    for k in range(i, len(lines)):
        if lines[k] == ")":
            return (start, k)
    return None


def extract(lines, name, emitted):
    """返回 (原文, 起始行号)。支持 func / 单行 var / var 分组。"""
    pats = [
        re.compile(r"^func \(?[^)]*\)?\s*" + re.escape(name) + r"\s*\("),
        re.compile(r"^func " + re.escape(name) + r"\s*\("),
        re.compile(r"^var " + re.escape(name) + r"\b"),
        re.compile(r"^const " + re.escape(name) + r"\b"),
    ]
    start = None
    for i, line in enumerate(lines):
        if any(p.match(line) for p in pats):
            start = i
            break

    if start is None:
        # 可能写在 var ( ... ) 分组里：整组一起搬，不能只搬那一行（会丢 var 关键字）
        for i, line in enumerate(lines):
            if re.match(r"^\t" + re.escape(name) + r"\s*=", line):
                rng = group_range(lines, i)
                if rng is None:
                    break
                key = ("group", rng[0])
                if key in emitted:
                    return "", 0
                emitted.add(key)
                return "\n".join(lines[rng[0]:rng[1] + 1]), rng[0] + 1
        raise SystemExit("找不到定义：%s" % name)

    # 向前收集紧邻的注释
    head = start
    while head > 0 and lines[head - 1].startswith("//"):
        head -= 1
    depth = 0
    end = start
    started = False
    for i in range(start, len(lines)):
        line = lines[i]
        depth += line.count("{") - line.count("}")
        depth += line.count("(") - line.count(")")
        if "{" in line or "(" in line:
            started = True
        if started and depth <= 0:
            end = i
            break
        if not started and line.rstrip().endswith(("}", ")")) is False and i > start:
            end = i
            break
        end = i
    return "\n".join(lines[head:end + 1]), head + 1


out = []
missing = []
emitted = set()
for fname, names in WANT:
    lines = read(os.path.join(SRC, fname))
    for n in names:
        try:
            block, ln = extract(lines, n, emitted)
        except SystemExit as e:
            missing.append(str(e))
            continue
        if not block:
            continue
        out.append("// ---- 摘自 %s:%d ----\n%s" % (fname, ln, block))

if missing:
    sys.stderr.write("\n".join(missing) + "\n")
    sys.exit(1)

print("\n\n".join(out))
