// SPDX-License-Identifier: Apache-2.0

package main

// Pins for issue #9 items 1 and 2: the retained state of the coverage.py
// and istanbul readers stays bounded by the diff, and the fixed
// malformed-report Reason never carries report bytes. Each mutant the
// review left green must fail the matching test below by assertion.

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Mutation: coverage.go:837 in parseCoveragePyLineArray,
// `if changedLine(changed, n) { state[n] |= bits }` -> `if true`: the
// retained state grows with every value of the executed-lines array, not
// the diff. parseCoveragePyJSON exposes the retained state as its returned
// map (one entry per retained line), so the length assertion below pins
// it directly — no heap measurement needed: with the mutant the returned
// map holds N entries instead of 1.
func TestCoveragePyRetainedStateBoundedByDiff(t *testing.T) {
	const n = 200_000 // distinct executed lines, far beyond any diff
	const changed = 100_000
	var b strings.Builder
	b.WriteString(`{"files":{"/w/lib.py":{"executed_lines":[`)
	for i := 1; i <= n; i++ {
		if i > 1 {
			b.WriteByte(',')
		}
		b.WriteString(fmt.Sprint(i))
	}
	b.WriteString(`]}}}`)
	got, err := parseCoveragePyJSON(context.Background(), []byte(b.String()), coverFilter{
		keys:  map[string]string{"/w/lib.py": "lib.py"},
		lines: map[string][]int{"lib.py": {changed}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Errorf("retained files = %d, want 1: %+v", len(got), got)
	}
	lines := got["lib.py"]
	if len(lines) != 1 || !lines[changed] {
		t.Errorf("retained state = %d lines (want only the changed line %d): %+v", len(lines), changed, lines)
	}
}

// Mutation: coverage.go:944 in parseIstanbulFileStatements,
// `if !changedLine(changed, line) { continue }` -> `if false`: every
// statement of a matched file is retained instead of only the changed
// lines'. With thousands of statements the retained set passes the
// istanbulRetainedCap bound, so the mutant answers errIstanbulCap instead
// of a measurement; the fixed code measures the one changed statement and
// retains nothing else.
func TestIstanbulRetainedStateBoundedByDiff(t *testing.T) {
	const stmts = 3000   // statements on unchanged lines, thousands of them
	const changed = 1500 // the one changed line; statement id changed-1 starts there
	var b strings.Builder
	b.WriteString(`{"/w/src/m.ts":{"statementMap":{`)
	for i := 0; i < stmts; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "\"%d\":{\"start\":{\"line\":%d,\"column\":2},\"end\":{\"line\":%d,\"column\":10}}", i, i+1, i+1)
	}
	b.WriteString(`},"s":{`)
	for i := 0; i < stmts; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		// the changed line's statement never ran; the rest are irrelevant
		count := 1
		if i == changed-1 {
			count = 0
		}
		fmt.Fprintf(&b, "\"%d\":%d", i, count)
	}
	b.WriteString(`}}}`)
	got, err := parseIstanbulCover(context.Background(), []byte(b.String()), coverFilter{
		keys:  map[string]string{"/w/src/m.ts": "src/m.ts"},
		lines: map[string][]int{"src/m.ts": {changed}},
	})
	if err != nil {
		t.Fatalf("the changed line was not measured: %v", err)
	}
	want := map[string]map[int]bool{"src/m.ts": {changed: false}}
	if len(got) != 1 || len(got["src/m.ts"]) != 1 || !reflect.DeepEqual(got, want) {
		t.Errorf("istanbul = %v, want %v (only the changed line retained and measured)", got, want)
	}
}

// Mutation: coverage.go:533 in parseGoCover, the Atoi-failure branch
// `return nil, errMalformedReport` -> `return nil, err`: strconv.Atoi
// quotes the report text (the count field) in its NumError, so the
// reverted error leaks report bytes into the Reason. The key below is a
// matched one, so the line reaches the count parse.
func TestGoCoverBadCountFieldIsFixedReason(t *testing.T) {
	const marker = "ZZMARKER"
	_, err := parseGoCover(context.Background(),
		[]byte("mode: set\nfx/m.go:4.2,4.11 1 "+marker+"\n"),
		coverFilter{keys: map[string]string{"fx/m.go": "fx/m.go"}, lines: map[string][]int{"fx/m.go": {4, 5, 6, 7}}})
	if err == nil {
		t.Fatal("a non-numeric count field was accepted")
	}
	if err != errMalformedReport {
		t.Errorf("err = %v, want the fixed malformed-report reason", err)
	}
	if strings.Contains(err.Error(), marker) {
		t.Errorf("the reason echoes the report's count field: %q", err.Error())
	}
}

// Mutation: coverage.go:608 in jsonWalker.token, the syntax-error branch
// `return nil, errMalformedReport` -> `return nil, err`: a decoder error
// can quote input bytes; report parsing must expose only the fixed
// malformed-report reason. The syntax error below happens inside a matched
// file, after the matched key, on bytes that carry a marker.
func TestCoveragePyJSONSyntaxErrorInsideMatchedFileIsFixedReason(t *testing.T) {
	const marker = "ZZMARKER"
	doc := `{"files":{"/w/lib.py":{"executed_lines":[2,3,` + marker + `]}}}`
	_, err := parseCoveragePyJSON(context.Background(), []byte(doc), coverFilter{
		keys:  map[string]string{"/w/lib.py": "lib.py"},
		lines: map[string][]int{"lib.py": {2, 3}},
	})
	if err == nil {
		t.Fatal("a syntax error inside the matched file was accepted")
	}
	if err != errMalformedReport {
		t.Errorf("err = %v, want the fixed malformed-report reason", err)
	}
	if strings.Contains(err.Error(), marker) {
		t.Errorf("the reason echoes the report bytes: %q", err.Error())
	}
}
