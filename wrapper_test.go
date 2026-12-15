// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

func TestBaseTestWrapper(t *testing.T) {
	f := newFixture(t, map[string]string{
		".oxred/policy.toml": `test_wrapper = ["scripts/db.sh", "two words"]`,
		"scripts/db.sh": `#!/bin/sh
[ "$1" = "two words" ] && [ -f go.mod ] || exit 42
shift
export FX_TEST_DSN=ready
exec "$@"
`,
		"app/go.mod": "module fx\n\ngo 1.22\n",
		"app/m.go":   "package fx\nfunc Valid(n int) bool { return n > 0 }\n",
		"app/old_test.go": `package fx
import ("os"; "testing")
func TestExisting(t *testing.T) {
 if os.Getenv("FX_TEST_DSN") != "ready" { t.Skip() }
}
`,
	}, map[string]string{
		".oxred/policy.toml": "invalid",
		"scripts/db.sh":      "#!/bin/sh\nexit 43\n",
		"app/m.go":           "package fx\nfunc Valid(n int) bool { return n >= 0 }\n",
		"app/m_test.go": `package fx
import ("os"; "testing")
func TestZero(t *testing.T) {
 if os.Getenv("FX_TEST_DSN") != "ready" { t.Skip() }
 if !Valid(0) { t.Fatal("zero") }
}
`,
	})
	r := f.run("--prod", "app/m.go")
	expect(t, r, "RED", map[string]string{"TestZero": vRed})
	if r.Coverage == nil || r.Coverage.Covered == 0 || r.LineMutants == nil || r.LineMutants.Killed == 0 {
		t.Errorf("coverage %+v, mutants %+v", r.Coverage, r.LineMutants)
	}
	for _, run := range r.Runs {
		if run.Variant == "base" && run.Counts[oPass] == 1 {
			return
		}
	}
	t.Errorf("missing wrapped base pass: %+v", r.Runs)
}

func TestMissingBaseWrapper(t *testing.T) {
	f := newFixture(t, map[string]string{
		".oxred/policy.toml": `test_wrapper = ["scripts/db.sh"]`,
		"m.go":               "package fx\nconst N = 0\n",
		"go.mod":             "module fx\n\ngo 1.22\n",
	}, map[string]string{
		"m.go":          "package fx\nconst N = 1\n",
		"scripts/db.sh": "#!/bin/sh\nexit 42\n",
		"m_test.go":     "package fx\nimport \"testing\"\nfunc TestPlain(t *testing.T) { if N != 1 { t.Fail() } }\n",
	})
	expect(t, f.run("--prod", "m.go"), "RED", nil)
}

func TestInvalidWrapperPath(t *testing.T) {
	for _, config := range []string{`TEST_WRAPPER = ["../db.sh"]`, `test_wrapper = []`, `Test_Wrapper = []`} {
		if _, err := parsePolicyConfig([]byte(config)); err == nil {
			t.Errorf("accepted invalid wrapper %s", config)
		}
	}
	f := newFixture(t, map[string]string{".oxred/policy.toml": `test_wrapper = ["../db.sh"]`}, nil)
	r := f.run()
	if r.Verdict != "ERROR" || !strings.Contains(r.Error, "repository-relative") {
		t.Fatalf("wanted path error, got %s %s", r.Verdict, r.Error)
	}
}
