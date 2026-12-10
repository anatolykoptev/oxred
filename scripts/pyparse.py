# SPDX-License-Identifier: Apache-2.0
# oxred: list pytest tests in one file with their extents (stdlib ast).
# Usage: python3 -I pyparse.py FILE
#   -> {"tests":[{name,start,end,refs}],"helpers":{name:[start,end]},"comments":[[start,end]]|null}
# Every position is a UTF-8 byte offset into the file's exact bytes (end exclusive).
# No line number leaves this script: Python counts a lone carriage return as a
# line break and git does not, so the caller turns offsets into rows, once.
import ast
import io
import json
import re
import sys
import tokenize

raw = open(sys.argv[1], "rb").read()
text = raw.decode("utf-8")  # not UTF-8: a parse error, as for any other reader
bom = 3 if text.startswith("﻿") else 0
if bom:
    text = text[1:]
# Python's own rows: a line ends at \r\n, \r or \n. ast and tokenize both read
# this normalised text, so their (row, column) pairs index `rows` directly.
parts = re.split(r"(\r\n|\r|\n)", text)
rows, terms = parts[slice(0, None, 2)], parts[slice(1, None, 2)]
row_start = [bom]  # byte offset of the first byte of each row
for i, r in enumerate(rows[:-1]):
    row_start.append(row_start[-1] + len(r.encode("utf-8")) + len(terms[i]))
tree = ast.parse("\n".join(rows))


def at(row, col):
    """byte offset of ast's (1-based row, UTF-8 byte column)"""
    return row_start[row - 1] + col


def seg(node):
    """whole rows from the first decorator (or the node) to the node's end"""
    first = min([node.lineno] + [d.lineno for d in getattr(node, "decorator_list", [])])
    return row_start[first - 1], at(node.end_lineno, node.end_col_offset)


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


def comments():
    """the byte range of every comment, from the language's own tokenizer;
    None when it cannot tokenize the file"""
    out = []
    try:
        for tok in tokenize.generate_tokens(io.StringIO("\n".join(rows)).readline):
            if tok.type == tokenize.COMMENT:
                (r0, c0), (r1, c1) = tok.start, tok.end
                out.append([at(r0, len(rows[r0 - 1][:c0].encode("utf-8"))), at(r1, len(rows[r1 - 1][:c1].encode("utf-8")))])
    except (tokenize.TokenError, SyntaxError):
        return None
    return out


tests, helpers = [], {}
for node in tree.body:
    if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)) and node.name.startswith("test"):
        s, e = seg(node)
        tests.append(dict(name=node.name, start=s, end=e, refs=refs(node)))
    elif isinstance(node, ast.ClassDef) and node.name.startswith("Test"):
        for m in node.body:
            if isinstance(m, (ast.FunctionDef, ast.AsyncFunctionDef)) and m.name.startswith("test"):
                s, e = seg(m)
                tests.append(dict(name=node.name + "::" + m.name, start=s, end=e, refs=refs(m)))
            elif isinstance(m, (ast.FunctionDef, ast.AsyncFunctionDef)):
                helpers[node.name + "." + m.name] = list(seg(m))
    elif isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
        helpers[node.name] = list(seg(node))
    elif isinstance(node, (ast.Assign, ast.AnnAssign)):
        targets = node.targets if isinstance(node, ast.Assign) else [node.target]
        for t in targets:
            if isinstance(t, ast.Name):
                helpers[t.id] = [row_start[node.lineno - 1], at(node.end_lineno, node.end_col_offset)]
print(json.dumps(dict(tests=tests, helpers=helpers, comments=comments())))
