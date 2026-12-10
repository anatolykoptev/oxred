// SPDX-License-Identifier: Apache-2.0

// oxred: list vitest tests in one spec file with their line extents,
// using the repo's own `typescript` package. Usage: node tsparse.cjs ROOT FILE UNRESOLVED_EXIT
// Prints {"tests":[{name,start,end,body,refs}],"helpers":{name:text},"spans":{name:[start,end]},"code":text}
// (spans: each helper's 1-based line extent in the file as git numbers it)
// where code is the file's text with every comment replaced by spaces (newlines
// kept), or null when the comments could not be located.
'use strict'
const fs = require('fs')
const path = require('path')
const [root, file, unresolvedExit] = process.argv.slice(2)
// Exits UNRESOLVED_EXIT (given by oxred, the one definition of it) when
// typescript does not resolve from ROOT; exit 3 when it resolves but cannot be
// used. oxred classifies from these statuses only.
let tsPath
try {
  tsPath = require.resolve('typescript', { paths: [root] })
} catch (e) {
  process.stderr.write('typescript not resolvable from ' + root + ': ' + e.message + '\n')
  process.exit(Number(unresolvedExit))
}
let ts
try {
  ts = require(tsPath)
} catch (e) {
  process.stderr.write('typescript at ' + tsPath + ' failed to load: ' + e.message + '\n')
  process.exit(3)
}
if (typeof ts.createSourceFile !== 'function') {
  process.stderr.write('typescript ' + ts.version + ' has no JS compiler API (7.x ships it only as unstable); oxred needs typescript <= 6 resolvable from ' + root + '\n')
  process.exit(3)
}
const src = fs.readFileSync(file, 'utf8')
const kind = /\.(tsx|jsx)$/.test(file) ? ts.ScriptKind.TSX : ts.ScriptKind.TS
const sf = ts.createSourceFile(file, src, ts.ScriptTarget.Latest, true, kind)
const line = (pos) => sf.getLineAndCharacterOfPosition(pos).line + 1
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
        tests.push({ name, start: line(node.getStart(sf)), end: line(node.getEnd()), body: node.getText(sf), refs: [...refs] })
        return
      }
    }
  }
  ts.forEachChild(node, (c) => visit(c, stack))
}
const helpers = {}
const spans = {}
const addHelper = (name, st) => {
  helpers[name] = st.getText(sf)
  spans[name] = [line(st.getStart(sf)), line(st.getEnd())]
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
// never taken for a comment (a raw scanner loop mis-lexes regex literals).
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
function maskedCode() {
  const chars = src.split('')
  const blank = (pos, end) => {
    for (let i = pos; i < end; i++) if (chars[i] !== '\n') chars[i] = ' '
  }
  const notJsx = sf.languageVariant !== ts.LanguageVariant.JSX
  for (const token of iterateTokens(sf)) {
    if (token.pos === token.end) continue
    if (token.kind !== K.JsxText) {
      ts.forEachLeadingCommentRange(src, token.pos === 0 ? (ts.getShebang(src) || '').length : token.pos, blank)
    }
    if (notJsx || canHaveTrailingTrivia(token)) ts.forEachTrailingCommentRange(src, token.end, blank)
  }
  return chars.join('')
}
let code = null
try {
  code = maskedCode()
} catch (e) {
  code = null
}
process.stdout.write(JSON.stringify({ tests, helpers, spans, code }))
