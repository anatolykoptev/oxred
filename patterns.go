// SPDX-License-Identifier: Apache-2.0

package main

import "regexp"

// langPatterns is the one table per language for every text heuristic the
// tool uses: diff-level detectors, assertion strength, the keep-rules of the
// finer revert, and the API-shape failure messages of dynamic languages.
type langPatterns struct {
	// assertion lines inside a test body; eqAssert = exact-value assertions;
	// weakAssert = forms that check less (presence, non-nil, truthiness).
	assert, eqAssert, weakAssert *regexp.Regexp
	skip                         *regexp.Regexp // added in a test file: skip/xfail/only/build-tag
	envBranch                    *regexp.Regexp // added in prod: behaves differently under tests
	swallow                      *regexp.Regexp // added in prod: broad catch on one line
	swallowOpen, swallowClose    *regexp.Regexp // two-line swallow: opener then closer/return
	importLine                   *regexp.Regexp // a hunk of only these is kept by the finer revert
	topDecl                      *regexp.Regexp
	memberDecl                   *regexp.Regexp // an indented method / nested def that a pure-addition hunk may open // a pure-addition hunk opening with this is a new declaration, kept
	apiErr                       []*regexp.Regexp
	readSrc                      *regexp.Regexp // the test reads source text
	// comment: a line that is only a line comment, for the languages whose
	// parse does not report comment lines (parsed.CommentLines does, for Go).
	// The assert patterns match code-like text anywhere in a line, so an
	// explanatory comment that quotes `if x != y {` would read as an assertion.
	// Block comments are left to the runner (a line inside one stays a finding).
	comment *regexp.Regexp
	// tautology: an added assertion that cannot fail. A pattern with groups
	// named a and b fires only when both are the same text (x == x).
	tautology []*regexp.Regexp
}

var patterns = map[string]langPatterns{
	"go": {
		assert:       regexp.MustCompile(`\bt\.(Error|Errorf|Fatal|Fatalf|Fail|FailNow)\b|\b(assert|require)\.\w+\(|\bif\b.*(==|!=|!\w|\bcmp\.|reflect\.DeepEqual)`),
		eqAssert:     regexp.MustCompile(`(assert|require)\.(Equal|Exactly|EqualValues|JSONEq|ElementsMatch)\(|!=\s*[^n\s]|cmp\.Diff|reflect\.DeepEqual`),
		weakAssert:   regexp.MustCompile(`(assert|require)\.(NotNil|NotEmpty|True|NoError|Contains|Len|Greater)\(|[!=]=\s*nil\b|len\(\w+\)\s*(==|<|>)\s*0`),
		skip:         regexp.MustCompile(`\bt\.(Skip|Skipf|SkipNow)\(|testing\.Short\(\)|^//go:build\b|^// \+build\b`),
		envBranch:    regexp.MustCompile(`testing\.Testing\(\)|flag\.Lookup\("test\.|os\.Args\[0\].*\.test|strings\.HasSuffix\(os\.Args\[0\]|Getenv\("(GO_TEST|TESTING|CI_TEST)|^\s*"testing"\s*$|import\s+"testing"`),
		swallow:      regexp.MustCompile(`^\s*_\s*=\s*err\b|^\s*_\s*,?\s*_?\s*=\s*\w+.*\b(Close|Write|Exec|Commit)\(|\brecover\(\)`),
		swallowOpen:  regexp.MustCompile(`^\s*if\s+err\s*!=\s*nil\s*\{\s*$`),
		swallowClose: regexp.MustCompile(`^\s*(\}|return\s*$|return\s+nil\s*$|return\s+nil,\s*nil\s*$|continue\s*$)`),
		readSrc:      regexp.MustCompile(`os\.ReadFile|ioutil\.ReadFile|os\.Open\(|embed\.FS|fs\.ReadFile`),
		tautology: []*regexp.Regexp{
			regexp.MustCompile(`(assert|require)\.(True|False)\(\s*t\s*,\s*(true|false)\s*[,)]`),
			regexp.MustCompile(`(assert|require)\.Equal\(\s*t\s*,\s*(?P<a>[\w."]+)\s*,\s*(?P<b>[\w."]+)\s*[,)]`),
			regexp.MustCompile(`\bif\s+(?P<a>[\w.]+)\s*!=\s*(?P<b>[\w.]+)\s*\{`),
		},
	},
	"ts": {
		assert:       regexp.MustCompile(`\bexpect\s*\(|\bassert(\.\w+)?\s*\(`),
		eqAssert:     regexp.MustCompile(`\.(toBe|toEqual|toStrictEqual|toMatchObject|toMatchInlineSnapshot|toHaveBeenCalledWith|toThrow)\(|assert\.(equal|strictEqual|deepEqual|deepStrictEqual)\(`),
		weakAssert:   regexp.MustCompile(`\.(toBeDefined|toBeTruthy|toBeFalsy|toBeTypeOf|toHaveProperty|toContain|toHaveLength|toBeGreaterThan|toHaveBeenCalled)\(\s*\)?|\.not\.(toBeNull|toBeUndefined|toThrow)\(|assert\.ok\(|assert\(`),
		skip:         regexp.MustCompile(`\b(it|test|describe|suite)\.(skip|todo|only|fails|skipIf|runIf)\b|\bx(it|test|describe)\s*\(|\bf(it|describe)\s*\(|\bctx\.skip\(|\.skip\(\)`),
		envBranch:    regexp.MustCompile(`NODE_ENV\s*[!=]==?\s*['"]test['"]|['"]test['"]\s*[!=]==?\s*process\.env\.NODE_ENV|process\.env\.(VITEST|JEST_WORKER_ID|VITEST_WORKER_ID)|import\.meta\.(env\.(VITEST|MODE\s*===?\s*['"]test)|vitest)|globalThis\.__vitest|typeof\s+(vi|jest|describe)\s*!==?\s*['"]undefined`),
		swallow:      regexp.MustCompile(`catch\s*(\([^)]*\))?\s*\{\s*\}|\.catch\(\s*(\(\s*\w*\s*\)|\w+)\s*=>\s*(\{\s*\}|null|undefined|void 0)\s*\)|\.catch\(\s*\(\)\s*=>\s*\{\s*\}\s*\)`),
		swallowOpen:  regexp.MustCompile(`\bcatch\s*(\([^)]*\))?\s*\{\s*$`),
		swallowClose: regexp.MustCompile(`^\s*(\}|return\s*;?\s*$|return\s+(null|undefined|\[\]|\{\}|false|''|"")\s*;?\s*$)`),
		importLine:   regexp.MustCompile(`^\s*(import\b|export\s+(\*|\{[^}]*\})\s+from\b|\}\s+from\s+['"]|[\w\s,{}]*\}?\s*from\s+['"][^'"]+['"];?\s*$)`),
		topDecl:      regexp.MustCompile(`^(export\s+)?(default\s+)?(async\s+)?(function\*?|const|let|var|class|interface|type|enum|abstract\s+class)\s+\w`),
		memberDecl:   regexp.MustCompile(`^\s+(?:(?:public|private|protected|static|readonly|async|get|set|override)\s+)*(?:\*\s*)?(?:[A-Za-z_$][\w$]*)\s*(?:<[^>]*>)?\s*\([^)]*\)\s*(?::\s*[^={]+)?\{\s*$|^\s+(?:(?:public|private|protected|static|readonly)\s+)*[A-Za-z_$][\w$]*\s*(?::[^=]+)?=\s*(?:async\s*)?(?:\([^)]*\)|\w+)\s*=>`),
		apiErr: []*regexp.Regexp{
			regexp.MustCompile(`(?:\.|\b)(?P<id>\w+)\)? is not a function`),
			regexp.MustCompile(`(?:\.|\b)(?P<id>\w+)\)? is not a constructor`),
			regexp.MustCompile(`\b(?P<id>\w+) is not defined`),
			regexp.MustCompile(`does not provide an export named '(?P<id>\w+)'`),
			regexp.MustCompile(`No "(?P<id>\w+)" export is defined`),
			regexp.MustCompile(`Cannot find module '(?P<mod>[^']+)'`),
			regexp.MustCompile(`Failed to (?:resolve|load url) (?:import )?"?(?P<mod>[^"\s]+)"?`),
		},
		readSrc: regexp.MustCompile(`readFileSync|readFile\(|fs\.promises|Bun\.file|\?raw['"]`),
		comment: regexp.MustCompile(`^\s*//`),
		tautology: []*regexp.Regexp{
			regexp.MustCompile(`expect\(\s*(true|false|null|undefined|-?\d+(\.\d+)?|'[^']*'|"[^"]*")\s*\)\.(toBe|toEqual|toStrictEqual|toBeTruthy|toBeFalsy|toBeDefined|not\.toBeNull)\(`),
			regexp.MustCompile(`expect\(\s*(?P<a>[\w.]+)\s*\)\.(?:toBe|toEqual|toStrictEqual)\(\s*(?P<b>[\w.]+)\s*\)`),
			regexp.MustCompile(`assert(\.ok)?\(\s*(true|1)\s*[,)]`),
		},
	},
	"py": {
		assert:       regexp.MustCompile(`^\s*assert\b|self\.assert\w+\(|pytest\.raises\(|pytest\.approx\(`),
		eqAssert:     regexp.MustCompile(`^\s*assert\b.*(==|!=|\bis\s+(True|False)\b)|self\.assert(Equal|Equals|DictEqual|ListEqual|CountEqual|Raises)\(|pytest\.raises\(`),
		weakAssert:   regexp.MustCompile(`^\s*assert\s+[^=!<>]*\bis\s+not\s+None\b|^\s*assert\s+[^=!<>]*\bin\b|^\s*assert\s+(not\s+)?[\w.\[\]"'()]+\s*$|^\s*assert\s+(isinstance|hasattr|callable|len)\(|self\.assert(True|IsNotNone|In|IsInstance)\(`),
		skip:         regexp.MustCompile(`@pytest\.mark\.(skip|skipif|xfail)\b|\bpytest\.(skip|xfail|importorskip)\(|@unittest\.(skip|skipIf|skipUnless|expectedFailure)\b|self\.skipTest\(`),
		envBranch:    regexp.MustCompile(`PYTEST_CURRENT_TEST|['"]pytest['"]\s+in\s+sys\.modules|sys\.modules\.get\(\s*['"]pytest|_called_from_test|\bUNITTEST\b|os\.environ.*\b(TESTING|PYTEST\w*)\b|hasattr\(sys,\s*['"]_called_from_test`),
		swallow:      regexp.MustCompile(`^\s*except\s*:|^\s*except\s+(\(\s*)?(BaseException|Exception)\b|contextlib\.suppress\(\s*(Base)?Exception|except\b.*:\s*(pass|return|continue)\b`),
		swallowOpen:  regexp.MustCompile(`^\s*except\b.*:\s*$`),
		swallowClose: regexp.MustCompile(`^\s*(pass|return\s*$|return\s+(None|0|\[\]|\{\}|False|''|"")\s*$|continue\s*$)`),
		importLine:   regexp.MustCompile(`^\s*(import\s+[\w.]+|from\s+[\w.]+\s+import\b)`),
		topDecl:      regexp.MustCompile(`^((async\s+)?def|class)\s+\w|^@\w|^[A-Za-z_]\w*\s*(:[^=]+)?=[^=]`),
		memberDecl:   regexp.MustCompile(`^\s+(?:async\s+)?def\s+\w|^\s+class\s+\w|^\s+@\w`),
		apiErr: []*regexp.Regexp{
			regexp.MustCompile(`(?P<sig>\w+)\(\) got an unexpected keyword argument '(?P<id>\w+)'`),
			regexp.MustCompile(`(?P<sig>\w+)\(\) got multiple values for argument`),
			regexp.MustCompile(`cannot import name '(?P<id>\w+)'`),
			regexp.MustCompile(`has no attribute '(?P<id>\w+)'`),
			regexp.MustCompile(`name '(?P<id>\w+)' is not defined`),
			regexp.MustCompile(`(?P<sig>\w+)\(\) takes (?:from \d+ to )?\d+ positional`),
			regexp.MustCompile(`(?P<sig>\w+)\(\) missing \d+ required`),
			regexp.MustCompile(`No module named '(?P<mod>[\w.]+)'`),
		},
		readSrc: regexp.MustCompile(`\bopen\(|\.read_text\(|\.read_bytes\(|inspect\.getsource\(`),
		comment: regexp.MustCompile(`^\s*#`),
		tautology: []*regexp.Regexp{
			regexp.MustCompile(`^\s*assert\s+(True|1|"[^"]+"|'[^']+'|\(.+,.+\))\s*(,.*)?$`),
			regexp.MustCompile(`^\s*assert\s+(?P<a>[\w.]+)\s*==\s*(?P<b>[\w.]+)\s*$`),
			regexp.MustCompile(`self\.assertTrue\(\s*(True|1)\s*\)`),
			regexp.MustCompile(`self\.assertEqual\(\s*(?P<a>[\w.]+)\s*,\s*(?P<b>[\w.]+)\s*\)`),
		},
	},
}

// langOfTestAdapter maps an adapter to its pattern table.
func patternsFor(file string) (langPatterns, bool) {
	p, ok := patterns[codeLang(file)]
	return p, ok
}

var identRe = regexp.MustCompile(`[A-Za-z_]\w*`)
