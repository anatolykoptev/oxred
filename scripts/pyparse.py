# SPDX-License-Identifier: Apache-2.0
# oxred: list pytest tests in one file with their line extents (stdlib ast).
# Usage: python3 -I pyparse.py FILE  ->  {"tests":[...],"helpers":{name:text}}
import ast
import json
import sys

src = open(sys.argv[1], encoding="utf-8").read()
lines = src.splitlines()
tree = ast.parse(src)


def seg(node):
    start = min([node.lineno] + [d.lineno for d in getattr(node, "decorator_list", [])])
    return start, node.end_lineno, "\n".join(lines[start - 1:node.end_lineno])


def refs(node):
    out = set()
    for n in ast.walk(node):
        if isinstance(n, ast.Name):
            out.add(n.id)
        elif isinstance(n, ast.Attribute):
            out.add(n.attr)
        elif isinstance(n, ast.arg):
            out.add(n.arg)
    return sorted(out)


tests, helpers = [], {}
for node in tree.body:
    if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)) and node.name.startswith("test"):
        s, e, body = seg(node)
        tests.append(dict(name=node.name, start=s, end=e, body=body, refs=refs(node)))
    elif isinstance(node, ast.ClassDef) and node.name.startswith("Test"):
        for m in node.body:
            if isinstance(m, (ast.FunctionDef, ast.AsyncFunctionDef)) and m.name.startswith("test"):
                s, e, body = seg(m)
                tests.append(dict(name=node.name + "::" + m.name, start=s, end=e, body=body, refs=refs(m)))
            elif isinstance(m, (ast.FunctionDef, ast.AsyncFunctionDef)):
                helpers[node.name + "." + m.name] = seg(m)[2]
    elif isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
        helpers[node.name] = seg(node)[2]
    elif isinstance(node, (ast.Assign, ast.AnnAssign)):
        targets = node.targets if isinstance(node, ast.Assign) else [node.target]
        for t in targets:
            if isinstance(t, ast.Name):
                helpers[t.id] = "\n".join(lines[node.lineno - 1:node.end_lineno])
print(json.dumps(dict(tests=tests, helpers=helpers)))
