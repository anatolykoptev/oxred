// SPDX-License-Identifier: Apache-2.0

// oxred: list vitest tests in one spec file with their extents,
// using the repo's own `typescript` package, or a pinned fallback when the
// repo's has no JS compiler API. Usage: node tsparse.cjs ROOT FILE UNRESOLVED_EXIT NO_COMPILER_API_EXIT [FALLBACK_ROOT]
// Prints {"tests":[{name,start,end,refs}],"helpers":{name:[start,end]},"comments":[[start,end]]|null,"literals":[[start,end]]|null}
// Every position is a UTF-8 byte offset into the file's exact bytes (end exclusive).
// No line number leaves this script: TypeScript counts U+2028 and U+2029 as line
// breaks and git does not, so the caller turns offsets into rows, once.
'use strict'
const fs = require('fs')
const path = require('path')
const [root, file, unresolvedExit, noCompilerAPIExit, fallbackRoot] = process.argv.slice(2)
// A fallback is only tried for a repo typescript that does not resolve or has
// no compiler API, and only the fallback's usable compiler API is accepted.
function loadTypeScript(from) {
  const tsPath = require.resolve('typescript', { paths: [from] })
  return require(tsPath)
}
function hasCompilerAPI(ts) {
  return ts !== null && typeof ts === 'object' && typeof ts.createSourceFile === 'function'
}
function usableFallback() {
  if (!fallbackRoot) return null
  try {
    const ts = loadTypeScript(fallbackRoot)
    return hasCompilerAPI(ts) ? ts : null
  } catch (e) {
    return null
  }
}
// Exits UNRESOLVED_EXIT or NO_COMPILER_API_EXIT (both given by oxred, the one
// definition of them) when typescript does not resolve from ROOT, or resolves
// but has no JS compiler API; exit 3 when it resolves but cannot be used at all
// (a load failure, invalid UTF-8). oxred classifies from these statuses only.
// The statuses and messages stay the repo's own when the fallback also fails.
let tsPath
let ts
try {
  tsPath = require.resolve('typescript', { paths: [root] })
} catch (e) {
  ts = usableFallback()
  if (!ts) {
    process.stderr.write('typescript not resolvable from ' + root + ': ' + e.message + '\n')
    process.exit(Number(unresolvedExit))
  }
}
let repoTS
if (!ts) {
  try {
    repoTS = ts = require(tsPath)
  } catch (e) {
    process.stderr.write('typescript at ' + tsPath + ' failed to load: ' + e.message + '\n')
    process.exit(3)
  }
}
if (!hasCompilerAPI(ts)) {
  ts = usableFallback()
  if (!ts) {
    process.stderr.write('typescript ' + repoTS.version + ' has no JS compiler API (7.x ships it only as unstable); oxred needs typescript <= 6 resolvable from ' + root + '\n')
    process.exit(Number(noCompilerAPIExit))
  }
}
// Strict decoding keeps the byte offsets below true: a replacement character
// is three bytes however many the invalid input had. The BOM stays in the text.
let src
try {
  src = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(fs.readFileSync(file))
} catch (e) {
  process.stderr.write(file + ' is not valid UTF-8\n')
  process.exit(3)
}
// u8[i]: the byte offset of UTF-16 index i (the length too).
const u8 = new Uint32Array(src.length + 1)
for (let i = 0, b = 0; i <= src.length; i++) {
  u8[i] = b
  if (i === src.length) break
  const c = src.charCodeAt(i)
  if (c < 0x80) b += 1
  else if (c < 0x800) b += 2
  else if (c >= 0xd800 && c < 0xdc00 && i + 1 < src.length) {
    b += 4
    i++
    u8[i] = b - 2 // the middle of a pair: never a position, kept monotonic
  } else b += 3
}
const kind = /\.(tsx|jsx)$/.test(file) ? ts.ScriptKind.TSX : ts.ScriptKind.TS
const sf = ts.createSourceFile(file, src, ts.ScriptTarget.Latest, true, kind)
const TEST = new Set(['it', 'test'])
const SUITE = new Set(['describe', 'suite'])

// base callee name of it(...), it.skip(...), it.each(t)(...), test.concurrent.only(...)
function calleeBase(expr) {
  while (true) {
    if (ts.isIdentifier(expr)) return expr.text
    if (ts.isPropertyAccessExpression(expr)) { expr = expr.expression; continue }
    if (ts.isCallExpression(expr)) { expr = expr.expression; continue }
    if (ts.isTaggedTemplateExpression(expr)) { expr = expr.tag; continue }
    return null
  }
}
function title(arg) {
  if (!arg) return null
  if (ts.isStringLiteral(arg) || ts.isNoSubstitutionTemplateLiteral(arg)) return arg.text
  return arg.getText(sf)
}
const tests = []
const seen = new Map()
function visit(node, stack) {
  if (ts.isCallExpression(node)) {
    const base = calleeBase(node.expression)
    if (base && (TEST.has(base) || SUITE.has(base)) && node.arguments.length >= 1) {
      const t = title(node.arguments[0])
      if (t !== null) {
        if (SUITE.has(base)) {
          node.arguments.slice(1).forEach((a) => visit(a, stack.concat([t])))
          return
        }
        let name = stack.concat([t]).join(' > ')
        const n = (seen.get(name) || 0) + 1
        seen.set(name, n)
        if (n > 1) name += ' #' + n
        const refs = new Set()
        const walk = (x) => { if (ts.isIdentifier(x)) refs.add(x.text); ts.forEachChild(x, walk) }
        walk(node)
        tests.push({ name, start: u8[node.getStart(sf)], end: u8[node.getEnd()], refs: [...refs] })
        return
      }
    }
  }
  ts.forEachChild(node, (c) => visit(c, stack))
}
const helpers = {}
const addHelper = (name, st) => {
  helpers[name] = [u8[st.getStart(sf)], u8[st.getEnd()]]
}
for (const st of sf.statements) {
  if (ts.isFunctionDeclaration(st) && st.name) addHelper(st.name.text, st)
  else if (ts.isVariableStatement(st)) {
    for (const d of st.declarationList.declarations) if (ts.isIdentifier(d.name)) addHelper(d.name.text, st)
  } else if (ts.isClassDeclaration(st) && st.name) addHelper(st.name.text, st)
}
visit(sf, [])

// The comment walk below is ported from ts-api-utils (iterateTokens, iterateComments,
// canHaveTrailingTrivia), MIT License; see NOTICE. It finds every comment the way the
// TypeScript parser does: the leading and trailing comment ranges of each token of the
// syntax tree, so a `//` or a `/*` inside a string, a template or a regular expression is
// never taken for a comment (a raw scanner loop mis-lexes regex literals). The same token
// walk yields every literal: a string, a regular expression and each part of a template
// literal. Their text is not code, so the caller blanks it too; a template substitution
// is a separate expression node, not one of these tokens, so `${expect(x)}` keeps its call.
const K = ts.SyntaxKind
const isJsxElementOrFragment = (n) => n.kind === K.JsxElement || n.kind === K.JsxFragment
const isJsDoc = (n) => n.kind >= K.FirstJSDocNode && n.kind <= K.LastJSDocNode
function* iterateTokens(root) {
  const queue = []
  let node = root
  while (true) {
    if (node.kind >= K.FirstToken && node.kind <= K.LastToken) {
      yield node
    } else {
      // JSDoc blocks are comments: the next token's leading range reports them
      const children = node.getChildren(sf).filter((c) => !isJsDoc(c))
      if (children.length === 1) {
        node = children[0]
        continue
      }
      for (let i = children.length - 1; i >= 0; --i) queue.push(children[i])
    }
    if (queue.length === 0) break
    node = queue.pop()
  }
}
function canHaveTrailingTrivia(token) {
  switch (token.kind) {
    case K.CloseBraceToken:
      return token.parent.kind !== K.JsxExpression || !isJsxElementOrFragment(token.parent.parent)
    case K.GreaterThanToken:
      switch (token.parent.kind) {
        case K.JsxClosingElement:
        case K.JsxClosingFragment:
          return !isJsxElementOrFragment(token.parent.parent.parent)
        case K.JsxOpeningElement:
          return token.end !== token.parent.end
        case K.JsxOpeningFragment:
          return false
        case K.JsxSelfClosingElement:
          return token.end !== token.parent.end || !isJsxElementOrFragment(token.parent.parent)
      }
  }
  return true
}
const LITERAL = new Set([K.StringLiteral, K.RegularExpressionLiteral, K.NoSubstitutionTemplateLiteral, K.TemplateHead, K.TemplateMiddle, K.TemplateTail])
function maskRanges() {
  const comments = []
  const literals = []
  const add = (pos, end) => comments.push([u8[pos], u8[end]])
  const notJsx = sf.languageVariant !== ts.LanguageVariant.JSX
  for (const token of iterateTokens(sf)) {
    if (LITERAL.has(token.kind)) literals.push([u8[token.getStart(sf)], u8[token.end]])
    if (token.pos === token.end) continue
    if (token.kind !== K.JsxText) {
      ts.forEachLeadingCommentRange(src, token.pos === 0 ? (ts.getShebang(src) || '').length : token.pos, add)
    }
    if (notJsx || canHaveTrailingTrivia(token)) ts.forEachTrailingCommentRange(src, token.end, add)
  }
  return { comments, literals }
}
let comments = null
let literals = null
try {
  const ranges = maskRanges()
  comments = ranges.comments
  literals = ranges.literals
} catch (e) {
  comments = null
  literals = null
}
process.stdout.write(JSON.stringify({ tests, helpers, comments, literals }))
