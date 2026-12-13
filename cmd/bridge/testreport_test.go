package main

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Machine-readable test records for scripts/test.sh. This file only emits; the
// shell does all formatting. Enable with BRIDGE_TEST_PROTOCOL=stdout|file.
//
// Stdout mode writes to fd 3: cmd/go starts the test binary with that fd as the
// original stdout, so records reach the runner while the test's own output is
// captured into raw.log. File mode appends to BRIDGE_TEST_PROTOCOL_FILE, for
// probes that die before TestMain can flush its summary. Records are plain
// non-indented lines that do not start with "=== ", so `go test`'s own parser
// ignores them and raw.log stays readable.
//
// Record grammar (one record per line, fields contain no newline):
//
//	RUN <pkg>                 a test process started and reached its hooks
//	TESTMAIN <start|done>     whether this package's TestMain ran to its summary
//	BEGIN <file>:<line> <id>  bracket: a top-level test is running
//	TEST <PASS|FAIL> <id> <ms>
//	ASSERT <file>:<line>: <msg>
//	NOTE <id> <msg>
//	CRASH <file>:<line> <pkg> <detail>   a test file failed to load
//	SUMMARY <begin> <test> <crash>       the record-set total the runner saw
//	DIED <kind> <detail>      (crash probes only) the process is about to die

const (
	protocolStdout = "stdout"
	protocolFile   = "file"

	// The fd carrying records back to the runner in stdout mode.
	protocolFdEnv = "BRIDGE_TEST_PROTOCOL_FD"
	// File the records are appended to in file mode.
	protocolFileEnv = "BRIDGE_TEST_PROTOCOL_FILE"
)

var (
	protocolOnce sync.Once
	protocolW    *bufio.Writer
	protocolMu   sync.Mutex
	protocolPkg  = "cloudflare-subdomain-bridge/cmd/bridge"

	beginCount int
	testCount  int
	crashCount int
)

// recordTotals is the record set the runner compares against its own count.
type recordTotals struct{ begin, test, crash int }

// TestMain emits the process header and the record-set total, then hands over
// to testing.Main unchanged (the exit status is never altered).
func TestMain(m *testing.M) {
	w := protocolSink()
	if w != nil {
		emit(w, "RUN %s", protocolPkg)
		emit(w, "TESTMAIN start")
		flushProtocol()
	}
	code := m.Run()
	total := recordCounts()
	if w != nil {
		emit(w, "SUMMARY %d %d %d", total.begin, total.test, total.crash)
		emit(w, "TESTMAIN done")
		flushProtocol()
	}
	os.Exit(code)
}

// protocolSink opens the record sink once and returns nil when reporting is
// off, which is the ordinary case for `go test` and for CI.
func protocolSink() io.Writer {
	protocolOnce.Do(func() {
		switch os.Getenv("BRIDGE_TEST_PROTOCOL") {
		case protocolFile:
			if path := os.Getenv(protocolFileEnv); path != "" {
				if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
					protocolW = bufio.NewWriter(f)
				}
			}
		case protocolStdout:
			if fd, err := strconv.Atoi(os.Getenv(protocolFdEnv)); err == nil && fd > 2 {
				protocolW = bufio.NewWriter(os.NewFile(uintptr(fd), "protocol"))
			}
		}
	})
	if protocolW == nil {
		return nil
	}
	return appendOnly{protocolW}
}

// protoOff reports whether reporting is disabled, so every hook short-circuits.
func protoOff() bool { return protocolSink() == nil }

func recordCounts() recordTotals {
	protocolMu.Lock()
	defer protocolMu.Unlock()
	return recordTotals{beginCount, testCount, crashCount}
}

// appendOnly sends records out a line at a time so a dying process loses at
// most the line it was writing: a killed probe leaves everything before it.
type appendOnly struct{ w *bufio.Writer }

func (a appendOnly) Write(p []byte) (int, error) {
	a.w.Write(p)
	a.w.Flush()
	return len(p), nil
}

func emit(w io.Writer, format string, a ...any) {
	if w == nil {
		return
	}
	fmt.Fprintf(w, format+"\n", a...)
}

func flushProtocol() {
	if protocolW == nil {
		return
	}
	protocolMu.Lock()
	defer protocolMu.Unlock()
	protocolW.Flush()
}

// cleanRecord makes a value safe for one record line and bounds its length.
func cleanRecord(s string) string {
	s = strings.NewReplacer("\n", "\\n", "\r", "\\r", "\t", " ").Replace(s)
	if len(s) > 400 {
		s = s[:400] + "…"
	}
	return s
}

// frameOf maps a call stack to the first frame in this package's test files,
// relative to the repo root, as "file:line".
//
// Callers evaluate frameOf at the call site, because a variadic emit() adds its
// own frame above it. Frames are scanned until runtime.Caller stops, so an
// off-by-N skip costs precision, never an "unknown" answer.
func frameOf(skip int) string {
	root := repoRoot()
	for i := skip; i < 64; i++ {
		_, file, line, ok := runtime.Caller(i)
		if !ok {
			break
		}
		if !strings.HasSuffix(file, "_test.go") {
			continue
		}
		if rel, err := filepath.Rel(root, file); err == nil {
			file = rel
		}
		return fmt.Sprintf("%s:%d", file, line)
	}
	return "unknown:0"
}

// repoRoot is the directory holding go.mod (three levels above this file).
func repoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}

// bracket is one top-level test's BEGIN/TEST pair.
type bracket struct {
	t      *testing.T
	id     string
	site   string
	finish func(failed bool)
}

// begin opens the reporting bracket for a top-level test.
func begin(t *testing.T) *bracket {
	b := &bracket{t: t, id: t.Name()}
	if protoOff() {
		return b
	}
	b.site = frameOf(2)
	protocolMu.Lock()
	beginCount++
	protocolMu.Unlock()
	emit(protocolSink(), "BEGIN %s %s", b.site, b.id)
	now := time.Now()
	b.finish = func(failed bool) {
		ms := time.Since(now).Milliseconds()
		verdict := "PASS"
		if failed {
			verdict = "FAIL"
		}
		protocolMu.Lock()
		testCount++
		protocolMu.Unlock()
		emit(protocolSink(), "TEST %s %s %d", verdict, b.id, ms)
		flushProtocol()
	}
	return b
}

// end closes the bracket; defer it so a subtest failure still records.
func (b *bracket) end() {
	if b.finish != nil {
		b.finish(b.t.Failed())
	}
}

// fail records a failure with its source location, then fails the test so the
// engine reports it as usual.
func (b *bracket) fail(format string, a ...any) {
	emit(protocolSink(), "ASSERT %s: %s", frameOf(2), cleanRecord(fmt.Sprintf(format, a...)))
	b.t.Helper()
	b.t.Fatalf(format, a...)
}

// errorf records a failure with its source location and continues.
func (b *bracket) errorf(format string, a ...any) {
	emit(protocolSink(), "ASSERT %s: %s", frameOf(2), cleanRecord(fmt.Sprintf(format, a...)))
	b.t.Helper()
	b.t.Errorf(format, a...)
}

// note writes a diagnostic under the currently running test.
func (b *bracket) note(format string, a ...any) {
	emit(protocolSink(), "NOTE %s %s", b.id, cleanRecord(fmt.Sprintf(format, a...)))
}

// emitTestCrash records a test file that failed to load: a whole-file load
// failure is its own record, never folded into a preceding test.
func emitTestCrash(pkgPath, detail string) {
	protocolMu.Lock()
	crashCount++
	protocolMu.Unlock()
	emit(protocolSink(), "CRASH %s %s %s", frameOf(1), pkgPath, cleanRecord(detail))
	flushProtocol()
}

// emitProbeDeath lets a crash probe announce how it is about to die.
func emitProbeDeath(kind, detail string) {
	emit(protocolSink(), "DIED %s %s", kind, cleanRecord(detail))
	flushProtocol()
}

// --- Test discovery, so a whole-file load failure is attributed correctly ---

var (
	testFuncDecl = regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]+)\(`)
	testCall     = regexp.MustCompile(`\b(t|b|f)\.Run\("([^"]+)"`)
)

// declaredTests lists the top-level Test functions declared in a Go test file.
func declaredTests(path string) []string {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var names []string
	for _, m := range testFuncDecl.FindAllStringSubmatch(string(src), -1) {
		names = append(names, m[1])
	}
	return names
}

// referencedTests lists test identifiers a file uses. It parses the file when
// it can and falls back to a scan when it cannot: a file with a syntax error is
// exactly the case this serves.
func referencedTests(path string) []string {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	own := map[string]bool{}
	for _, name := range declaredTests(path) {
		own[name] = true
	}
	f, perr := parser.ParseFile(gotoken.NewFileSet(), path, src, 0)
	if perr == nil {
		var names []string
		ast.Inspect(f, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && !own[id.Name] && testFuncDecl.MatchString("func "+id.Name+"(") {
				names = append(names, id.Name)
			}
			return true
		})
		return names
	}
	var names []string
	seen := map[string]bool{}
	for _, m := range testFuncDecl.FindAllStringSubmatch(string(src), -1) {
		if name := m[1]; !own[name] && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

// subtestNames lists the subtests a test function creates, so a death inside a
// subtest is attributed to the subtest that was running.
func subtestNames(path, test string) []string {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	text := string(src)
	start := strings.Index(text, "\nfunc "+test+"(")
	if start < 0 {
		return nil
	}
	body := text[start:]
	if i := strings.Index(body[1:], "\nfunc "); i >= 0 {
		body = body[:i+1]
	}
	var names []string
	for _, m := range testCall.FindAllStringSubmatch(body, -1) {
		names = append(names, m[2])
	}
	return names
}
