package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fillTainted sets every exported, json-visible field reachable from v to a
// non-zero value: strings (and string-kind types, map keys included) get
// taint, slices one element, maps one entry, pointers are allocated, bools
// are true and numbers 1. It is the oracle for "the whole report": a field
// added to the report tomorrow is filled without anyone listing it here.
func fillTainted(v reflect.Value, taint string) {
	switch v.Kind() {
	case reflect.String:
		v.SetString(taint)
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1)
	case reflect.Ptr:
		v.Set(reflect.New(v.Type().Elem()))
		fillTainted(v.Elem(), taint)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillTainted(v.Index(0), taint)
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		k := reflect.New(v.Type().Key()).Elem()
		fillTainted(k, taint)
		e := reflect.New(v.Type().Elem()).Elem()
		fillTainted(e, taint)
		m.SetMapIndex(k, e)
		v.Set(m)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			if !f.IsExported() || f.Tag.Get("json") == "-" {
				continue
			}
			fillTainted(v.Field(i), taint)
		}
	}
}

// Everything the report writer emits is terminal-safe: the report is filled
// with a taint that carries an ESC sequence, a bidi override, a zero-width
// space, a C1 control, a CR, a newline and a tab, written through
// marshalReport, and must decode to the same report filled with
// terminalSafe(taint): every string, key, list entry and map key, and
// nothing else lost on the way (a field a custom marshaller drops shows up as
// a difference).
//
// Mutation: make marshalReport return the bare json.MarshalIndent bytes (skip
// sanitiseJSON) and every tainted field comes back raw; a custom MarshalJSON
// on a report type that omits a field fails the same comparison.
func TestReportJSONRoundTripsSanitised(t *testing.T) {
	const taint = "\x1b[31mA‮B​\u009b\r\nC\tD"
	in, want := &report{}, &report{}
	fillTainted(reflect.ValueOf(in).Elem(), taint)
	fillTainted(reflect.ValueOf(want).Elem(), terminalSafe(taint))
	if want.Error != "[31mAB\nC\tD" {
		t.Fatalf("the oracle's sanitised taint is %q", want.Error)
	}
	b, err := marshalReport(in)
	if err != nil {
		t.Fatal(err)
	}
	got := &report{}
	if err := json.Unmarshal(b, got); err != nil {
		t.Fatalf("the report does not decode: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		gj, _ := json.MarshalIndent(got, "", "  ")
		wj, _ := json.MarshalIndent(want, "", "  ")
		t.Errorf("decoded report differs from the sanitised fill\n got: %s\nwant: %s", gj, wj)
	}
}

type collidingKeysNested struct {
	M map[string]int   `json:"m"`
	L []map[string]int `json:"l"`
}

// sanitiseJSON applies terminalSafe to keys as well as values, and
// terminalSafe is many-to-one: two keys that differ only by a stripped rune
// (here a zero-width space) serialise under the same key, and a consumer
// decoding the document keeps only the later entry. marshalReport must
// refuse such a document at any depth instead, while honest keys (an
// ordinary non-ASCII letter that terminalSafe keeps) and colliding value
// strings must still marshal.
//
// Mutation: replacing the rejectDuplicateKeys call in marshalReport by nil
// turns the first two cases RED BY ASSERTION.
func TestMarshalReportRejectsCollidingKeys(t *testing.T) {
	const zwsp = "\u200b" // stripped by terminalSafe (unicode.Cf)
	collide := map[string]int{"ab": 1, "a" + zwsp + "b": 2}
	tests := []struct {
		name    string
		in      any
		wantKey string // sanitised key the error must name; empty: must marshal
		want    []string
	}{
		{
			name:    "top-level map",
			in:      collide,
			wantKey: "ab",
		},
		{
			name:    "nested map field",
			in:      collidingKeysNested{M: collide},
			wantKey: "ab",
		},
		{
			name:    "map inside a slice element",
			in:      collidingKeysNested{L: []map[string]int{collide}},
			wantKey: "ab",
		},
		{
			name: "distinct non-ASCII keys marshal",
			in:   map[string]int{"a\u00e9b": 1, "ab": 2}, // é survives terminalSafe
			want: []string{"a\u00e9b", "ab"},
		},
		{
			name: "colliding value strings are not keys",
			in:   map[string]string{"k1": "ab", "k2": "a" + zwsp + "b"},
			want: []string{"k1", "k2"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, err := marshalReport(tc.in)
			if tc.wantKey != "" {
				if err == nil {
					t.Fatalf("colliding keys marshalled without error: %s", b)
				}
				if got := fmt.Sprintf("%q", tc.wantKey); !strings.Contains(err.Error(), got) {
					t.Errorf("error does not name the sanitised key %s: %v", got, err)
				}
				if !strings.Contains(err.Error(), "collided after sanitising") {
					t.Errorf("error does not say the keys collided after sanitising: %v", err)
				}
				if b != nil {
					t.Errorf("a refused document returned bytes: %s", b)
				}
				return
			}
			if err != nil {
				t.Fatalf("honest document refused: %v", err)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatalf("output does not decode: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Errorf("output holds %d keys, want %d: %s", len(got), len(tc.want), b)
			}
			for _, k := range tc.want {
				if _, ok := got[k]; !ok {
					t.Errorf("key %q missing from the output: %s", k, b)
				}
			}
		})
	}
}

// A real run's stdout is terminal-safe: --base names a ref that does not
// exist and carries an OSC sequence, git's error text echoes it into the
// report's error field, and every key and string of the decoded document must
// equal terminalSafe of itself.
//
// Mutation: write the report in runMain with an inline json.MarshalIndent
// instead of marshalReport and the error field comes back with the ESC and BEL
// bytes.
func TestRunMainJSONIsTerminalSafe(t *testing.T) {
	f := newFixture(t, map[string]string{"go.mod": "module x\n\ngo 1.22\n", "a.go": "package x\n"}, map[string]string{"a.go": "package x\n\nfunc F() int { return 1 }\n"})
	const ref = "\x1b]0;x\x07-no-such-ref"
	var stdout, stderr bytes.Buffer
	runMain([]string{"--repo", f.dir, "--base", ref, "--head", "HEAD", "--no-history"}, &stdout, &stderr, runMeta{})
	doc, strs := terminalSafeJSONDoc(t, stdout.Bytes())
	if m, _ := doc.(map[string]any); m == nil || !bytes.Contains([]byte(m["error"].(string)), []byte("no-such-ref")) {
		t.Fatalf("the ref did not reach the report, so the test proves nothing: %v", doc)
	}
	if strs == 0 {
		t.Fatal("no strings walked")
	}
}

// terminalSafeJSONDoc decodes a JSON document, asserts that every key and
// string in it equals terminalSafe of itself, and returns the document and the
// number of strings walked.
func terminalSafeJSONDoc(t *testing.T, b []byte) (any, int) {
	t.Helper()
	var doc any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, b)
	}
	var strs int
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			strs++
			if terminalSafe(x) != x {
				t.Errorf("string %q is not terminal-safe", x)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			for k, e := range x {
				walk(k)
				walk(e)
			}
		}
	}
	walk(doc)
	return doc, strs
}

// taintedHistory is a history file whose own name and whose agent label carry
// terminal escapes; the name is echoed by recheck and stats, the label by
// stats. It returns the path and the record written.
func taintedHistory(t *testing.T) string {
	t.Helper()
	h := filepath.Join(t.TempDir(), "h\x1b]0;x\x07.jsonl")
	if err := appendHistory(h, mk("o/a", 9, "aaaaaaaa", "NOT_RED", "2026-12-01T10:00:00Z", "dev\x1b[31min", "--repo", "/work/o/a", "--pr", "9")); err != nil {
		t.Fatal(err)
	}
	return h
}

// The recheck, stats and stats --pr writers are each their own call site of
// marshalReport; a tainted history path (and agent label) must come out
// terminal-safe from every one of them.
//
// Mutation: replace marshalReport with a bare json.MarshalIndent at
// recheck.go (recheckRun, --json) or at stats.go (statsMain, the totals or the
// --pr branch) and the matching test fails by assertion.
func TestRecheckJSONIsTerminalSafe(t *testing.T) {
	var out, errb bytes.Buffer
	code := recheckRun([]string{"--history", taintedHistory(t), "--json", "--dry-run"}, &out, &errb, recheckEnvOf(&fakeGH{}, &fakeRerun{}))
	if code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	doc, _ := terminalSafeJSONDoc(t, out.Bytes())
	if m, _ := doc.(map[string]any); m == nil || !strings.HasSuffix(m["history"].(string), "h]0;x.jsonl") {
		t.Fatalf("the tainted path did not reach the output, so the test proves nothing: %v", doc)
	}
}

func TestStatsJSONIsTerminalSafe(t *testing.T) {
	var out, errb bytes.Buffer
	if code := statsMain([]string{"--history", taintedHistory(t), "--json"}, &out, &errb); code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	doc, _ := terminalSafeJSONDoc(t, out.Bytes())
	m, _ := doc.(map[string]any)
	if m == nil || !strings.HasSuffix(m["history"].(string), "h]0;x.jsonl") || !strings.Contains(out.String(), "dev[31min") {
		t.Fatalf("the tainted path and agent did not reach the output, so the test proves nothing: %s", out.String())
	}
}

func TestStatsPRTimelineJSONIsTerminalSafe(t *testing.T) {
	var out, errb bytes.Buffer
	if code := statsMain([]string{"--history", taintedHistory(t), "--pr", "o/a#9", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	terminalSafeJSONDoc(t, out.Bytes())
	if !strings.Contains(out.String(), "dev[31min") {
		t.Fatalf("the tainted agent did not reach the output, so the test proves nothing: %s", out.String())
	}
}

// A run report whose per-run keys collide after sanitising ends as ERROR: the
// reduced report carries that verdict and the error, so the printed verdict,
// the --json file and the history row agree with the exit code.
// Mutation: make finalReport return the first marshalReport error as it is,
// without the reduced report -> this test goes RED by assertion.
func TestFinalReportEndsACollidingReportAsError(t *testing.T) {
	const zwsp = "\u200b" // stripped by terminalSafe (unicode.Cf)
	rep := &report{
		Tool:     "oxred",
		Verdict:  "RED",
		ExitCode: exitCodes["RED"],
		Reason:   "all 1 diff-derived test(s) fail on the reverted production code",
		Runs: []runSummary{{
			Variant:  "head",
			UnitErrs: map[string]string{"ab.py": "broken", "a" + zwsp + "b.py": "broken"},
		}},
		// A second field keyed by input paths: the reduced report must drop it too.
		Holdout: &holdoutReport{Dir: "h", Status: "pass", Tests: map[string][]tres{
			"test_ab.py::t": nil, "test_a" + zwsp + "b.py::t": nil,
		}},
	}
	b, err := finalReport(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "collided after sanitising") {
		t.Fatalf("the collision was not reported: %v", err)
	}
	if b == nil {
		t.Fatal("no reduced report was written")
	}
	if rep.Verdict != "ERROR" || rep.ExitCode != exitCodes["ERROR"] {
		t.Fatalf("the run did not end as ERROR: %s / %d", rep.Verdict, rep.ExitCode)
	}
	var doc map[string]any
	if jerr := json.Unmarshal(b, &doc); jerr != nil {
		t.Fatalf("the reduced report is not JSON: %v\n%s", jerr, b)
	}
	if doc["verdict"] != "ERROR" || !strings.Contains(fmt.Sprint(doc["error"]), "collided after sanitising") {
		t.Fatalf("the reduced report does not say ERROR and why: %s", b)
	}
	if strings.Contains(string(b), "unit_errors") || strings.Contains(string(b), "holdout") {
		t.Fatalf("the colliding detail is still in the report: %s", b)
	}
	if rep.Reason != "" || strings.Contains(string(b), "fail on the reverted") {
		t.Fatalf("the reason of the superseded verdict survived: %s", b)
	}
}
