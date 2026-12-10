# SPDX-License-Identifier: Apache-2.0
# oxred: list pytest tests in one file with their line extents (stdlib ast).
# Usage: python3 -I pyparse.py FILE  ->  {"tests":[...],"helpers":{name:text},"code":text-with-comments-blanked}
import ast
import io
import json
import re
import sys
import tokenize

src = open(sys.argv[1], encoding="utf-8").read()
# Python's universal newlines turn a lone carriage return into a line break that
# git does not see, so its line numbers would not be git's: such a file gets no
# comment-blanked text (the caller then reads the raw diff lines).
with open(sys.argv[1], "rb") as fh:
    lone_cr = re.search(rb"\r(?!\n)", fh.read()) is not None
lines = src.split("\n")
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


def masked(text):
    """text with every comment replaced by spaces (newlines kept), from the
    language's own tokenizer; None when it cannot tokenize the file."""
    if lone_cr:
        return None
    rows = text.split("\n")
    try:
        for tok in tokenize.generate_tokens(io.StringIO(text).readline):
            if tok.type == tokenize.COMMENT:
                (row, c0), (_, c1) = tok.start, tok.end
                rows[row - 1] = rows[row - 1][:c0] + " " * (c1 - c0) + rows[row - 1][c1:]
    except (tokenize.TokenError, SyntaxError):
        return None
    return "\n".join(rows)


tests, helpers, spans = [], {}, {}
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
                s, e, helpers[node.name + "." + m.name] = seg(m)
                spans[node.name + "." + m.name] = [s, e]
    elif isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
        s, e, helpers[node.name] = seg(node)
        spans[node.name] = [s, e]
    elif isinstance(node, (ast.Assign, ast.AnnAssign)):
        targets = node.targets if isinstance(node, ast.Assign) else [node.target]
        for t in targets:
            if isinstance(t, ast.Name):
                helpers[t.id] = "\n".join(lines[node.lineno - 1:node.end_lineno])
                spans[t.id] = [node.lineno, node.end_lineno]
print(json.dumps(dict(tests=tests, helpers=helpers, spans=spans, code=masked(src))))
