package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestProtocolHelpers checks the record helpers and discovery rules directly.
// In-process and hermetic; the shell-side contract is verified by
// scripts/test-runner-harness.sh.
func TestProtocolHelpers(t *testing.T) {
	b := begin(t)
	defer b.end()

	if got, want := cleanRecord("a\nb\r\nc\td"), "a\\nb\\r\\nc d"; got != want {
		t.Fatalf("cleanRecord = %q, want %q", got, want)
	}
	if got := cleanRecord(strings.Repeat("x", 500)); len(got) > 404 || !strings.HasSuffix(got, "…") {
		t.Fatalf("cleanRecord truncation = %d bytes, want a bounded value ending in an ellipsis", len(got))
	}
	site := frameOf(1)
	if !strings.HasSuffix(strings.SplitN(site, ":", 2)[0], "testreport_helpers_test.go") {
		b.fail("frameOf = %q, want this test file with a line number", site)
	}
	if _, err := os.Stat(filepath.Join(repoRoot(), "go.mod")); err != nil {
		t.Fatalf("repoRoot = %q, which holds no go.mod: %v", repoRoot(), err)
	}

	names := declaredTests("main_test.go")
	for _, want := range []string{"TestAuthMinimumKeyLength", "TestHostnameScopeBattery"} {
		if !contains(names, want) {
			t.Fatalf("declaredTests missed %s (got %v)", want, names)
		}
	}
	if subs := subtestNames("admin_test.go", "TestAdministrationAuthenticationAndListenerSeparation"); len(subs) != 0 {
		t.Fatalf("unexpected subtests: %v", subs)
	}

	// A file that does not parse still yields its declared and referenced names.
	dir := t.TempDir()
	broken := filepath.Join(dir, "broken_test.go")
	if err := os.WriteFile(broken, []byte("package main\nfunc TestBroken(t *testing.T) { broken }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := declaredTests(broken); len(got) != 1 || got[0] != "TestBroken" {
		t.Fatalf("declaredTests(broken) = %v", got)
	}
	if got := referencedTests(broken); len(got) != 0 {
		t.Fatalf("referencedTests(broken) = %v, want none beyond its own declarations", got)
	}
}

func contains(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

// TestSuiteFilesHaveBrackets holds the whole suite to the reporting contract:
// every top-level test in every test file opens with `b := begin(t)` and ends
// with `defer b.end()`. That is what lets the runner attribute output and a
// mid-test death to the right test, so the rule is enforced, not remembered.
// Files named *.probe_test.go are driven directly by the harness and excluded.
func TestSuiteFilesHaveBrackets(t *testing.T) {
	b := begin(t)
	defer b.end()

	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		b.fail("no test files in %s: %v", ".", err)
	}
	checked := 0
	for _, path := range files {
		if strings.HasSuffix(path, ".probe_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := string(src)
		for _, name := range declaredTests(path) {
			// TestMain is the process hook (it emits the SUMMARY record), and
			// TestProtocolHelpers only exercises helpers, so neither takes a
			// bracket; both are excluded from the "every test" rule.
			switch name {
			case "TestSuiteFilesHaveBrackets", "TestProtocolHelpers", "TestMain":
				continue
			}
			start := strings.Index(text, "\nfunc "+name+"(")
			body := text[start:]
			if i := strings.Index(body[1:], "\nfunc "); i >= 0 {
				body = body[:i+1]
			}
			if !strings.Contains(body, "begin(t)") || !strings.Contains(body, "defer b.end()") {
				b.errorf("%s: %s must open with begin(t) and defer b.end() for crash attribution", path, name)
			}
			checked++
		}
	}
	b.note("checked %d top-level tests in %d files", checked, len(files))
	if checked < 59 {
		b.fail("only %d tests checked; discovery is broken", checked)
	}
}

// TestCrashRecordShape pins the CRASH record's shape without emitting one: a
// real load failure cannot be produced in-process (a file that does not compile
// never reaches a test), so scripts/test-runner-harness.sh drives that path and
// this checks the formatting rules it relies on.
func TestCrashRecordShape(t *testing.T) {
	b := begin(t)
	defer b.end()
	detail := cleanRecord("fixture_test.go:3:5: undefined: nope\nsecond line")
	if strings.Contains(detail, "\n") {
		b.fail("cleanRecord left a newline in the CRASH detail: %q", detail)
	}
	if frameOf(1) == "unknown:0" {
		b.fail("frameOf returned no source location for a CRASH record")
	}
	b.note("crash-record fields are single-line and located")
}
