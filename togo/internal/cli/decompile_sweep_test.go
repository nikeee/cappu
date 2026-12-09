package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
)

// The JDK sweep is the decompiler's widest oracle: every class of a JDK module
// is decompiled and the output is compiled again with javac, package by
// package. It is opt-in (minutes, and it needs a JDK with its jmods):
//
//	CAPPU_DECOMPILE_SWEEP=java.base,java.desktop go test ./internal/cli/ -run TestDecompileSweep -v -timeout 60m
//
// CAPPU_DECOMPILE_SWEEP_OUT names a directory that keeps the result (the
// sources, one javac log per package, errors.txt, refusals.txt, summary.txt);
// without it a temporary one is used and only the summary is logged. The test
// asserts nothing about the numbers: they are compared by hand, before and
// after a change (see docs/testing.md).

var (
	// sweepRefusal is the comment over a refused body, or over the part of one
	// left as bytecode.
	sweepRefusal = regexp.MustCompile(`/\* cappu: (.*); the bytecode (of this part )?is:`)
	sweepDigits  = regexp.MustCompile(`\d+`)
	// sweepLineNumber is the `:<line>: error: ` of a javac diagnostic.
	sweepLineNumber = regexp.MustCompile(`:\d+: error: `)
)

func TestDecompileSweep(t *testing.T) {
	modules := os.Getenv("CAPPU_DECOMPILE_SWEEP")
	if modules == "" {
		t.Skip("set CAPPU_DECOMPILE_SWEEP to a comma-separated list of JDK modules to run the sweep")
	}
	javac, err := exec.LookPath("javac")
	if err != nil {
		t.Fatalf("the sweep needs javac on PATH: %v", err)
	}
	resolved, err := filepath.EvalSymlinks(javac)
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Dir(filepath.Dir(resolved))
	out := os.Getenv("CAPPU_DECOMPILE_SWEEP_OUT")
	if out == "" {
		out = t.TempDir()
	}
	out, err = filepath.Abs(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, module := range strings.Split(modules, ",") {
		module = strings.TrimSpace(module)
		sweepModule(t, home, module, filepath.Join(out, module))
	}
}

func sweepModule(t *testing.T, home, module, out string) {
	t.Helper()
	if err := os.RemoveAll(out); err != nil {
		t.Fatal(err)
	}
	extracted, sources, logs := filepath.Join(out, "jmod"), filepath.Join(out, "src"), filepath.Join(out, "logs")
	for _, dir := range []string{sources, logs} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	jmod := filepath.Join(home, "jmods", module+".jmod")
	if text, err := exec.Command(filepath.Join(home, "bin", "jmod"), "extract", "--dir", extracted, jmod).CombinedOutput(); err != nil {
		t.Fatalf("jmod extract %s: %v\n%s", jmod, err, text)
	}
	classes := filepath.Join(extracted, "classes")

	var files []string
	err := filepath.Walk(classes, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".class") {
			return err
		}
		// A nested class is written inside the file of its outer class.
		if base := filepath.Base(path); !strings.Contains(base, "$") && base != "module-info.class" {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	var mutex sync.Mutex
	failed := 0
	packages := map[string]bool{}
	sweepParallel(files, func(path string) {
		b, err := os.ReadFile(path)
		var text string
		if err == nil {
			text, err = DecompileToSourceWith(b, siblingsFor(path, b, nil))
		}
		rel, _ := filepath.Rel(classes, path)
		target := filepath.Join(sources, strings.TrimSuffix(rel, ".class")+".java")
		if err == nil {
			if err = os.MkdirAll(filepath.Dir(target), 0o755); err == nil {
				err = os.WriteFile(target, []byte(text), 0o644)
			}
		}
		mutex.Lock()
		defer mutex.Unlock()
		if err != nil {
			failed++
			t.Logf("%s: %v", rel, err)
			return
		}
		packages[filepath.Dir(rel)] = true
	})

	// One javac run per package, patched into the module: a package that does
	// not compile then hides nothing of the others.
	names := make([]string, 0, len(packages))
	for name := range packages {
		names = append(names, name)
	}
	sort.Strings(names)
	sweepParallel(names, func(pkg string) {
		patch, err := os.MkdirTemp("", "cappu-sweep")
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = os.RemoveAll(patch) }()
		target := filepath.Join(patch, "patch", pkg)
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Error(err)
			return
		}
		written, _ := filepath.Glob(filepath.Join(sources, pkg, "*.java"))
		// javac leaves out flow analysis (a catch of what nothing throws, a
		// missing return, a final assigned twice) in a run with other errors;
		// should-stop.ifError=FLOW runs it anyway, or a flow error the
		// decompiler adds to a package that fails already goes unseen.
		args := []string{
			"-proc:none", "-nowarn", "-XDignore.symbol.file", "-XDshould-stop.ifError=FLOW", "-Xmaxerrs", "100000", "-Xmaxwarns", "0",
			"--patch-module", module + "=" + filepath.Join(patch, "patch"), "-d", filepath.Join(patch, "out"),
		}
		for _, file := range written {
			b, err := os.ReadFile(file)
			if err != nil {
				t.Error(err)
				return
			}
			copied := filepath.Join(target, filepath.Base(file))
			if err := os.WriteFile(copied, b, 0o644); err != nil {
				t.Error(err)
				return
			}
			args = append(args, copied)
		}
		// javac exits non-zero on errors, which the log holds.
		text, _ := exec.Command(filepath.Join(home, "bin", "javac"), args...).CombinedOutput()
		log := strings.ReplaceAll(string(text), filepath.Join(patch, "patch")+string(filepath.Separator), "")
		if err := os.WriteFile(filepath.Join(logs, strings.ReplaceAll(pkg, string(filepath.Separator), ".")+".log"), []byte(log), 0o644); err != nil {
			t.Error(err)
		}
	})

	var errorLines []string
	written, _ := filepath.Glob(filepath.Join(logs, "*.log"))
	for _, log := range written {
		b, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		// An error is kept without its line number: a change that moves lines
		// then leaves the errors it did not touch as they were, and errors.txt
		// diffs. The log has the line and the source under it.
		for _, line := range strings.Split(string(b), "\n") {
			if strings.Contains(line, " error: ") {
				errorLines = append(errorLines, sweepLineNumber.ReplaceAllString(line, ": error: "))
			}
		}
	}
	sort.Strings(errorLines)

	refused, parts, sourceFiles := 0, 0, 0
	reasons := map[string]int{}
	err = filepath.Walk(sources, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sourceFiles++
		refused += strings.Count(string(b), "cappu: not decompiled")
		parts += strings.Count(string(b), "cappu: part not decompiled")
		for _, match := range sweepRefusal.FindAllStringSubmatch(string(b), -1) {
			reason := sweepDigits.ReplaceAllString(match[1], "N")
			if match[2] != "" {
				reason = "part: " + reason
			}
			reasons[reason]++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ordered := make([]string, 0, len(reasons))
	for reason := range reasons {
		ordered = append(ordered, reason)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if reasons[ordered[i]] != reasons[ordered[j]] {
			return reasons[ordered[i]] > reasons[ordered[j]]
		}
		return ordered[i] < ordered[j]
	})
	var histogram strings.Builder
	for _, reason := range ordered {
		fmt.Fprintf(&histogram, "%6d %s\n", reasons[reason], reason)
	}

	summary := fmt.Sprintf("module=%s files=%d failed=%d javac_errors=%d refused_bodies=%d refused_parts=%d\n",
		module, sourceFiles, failed, len(errorLines), refused, parts)
	for name, text := range map[string]string{
		"summary.txt":  summary,
		"errors.txt":   strings.Join(errorLines, "\n") + "\n",
		"refusals.txt": histogram.String(),
	} {
		if err := os.WriteFile(filepath.Join(out, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Log(strings.TrimSpace(summary))
}

// sweepParallel runs work over every item on all processors.
func sweepParallel(items []string, work func(string)) {
	queue := make(chan string)
	var group sync.WaitGroup
	for range runtime.NumCPU() {
		group.Add(1)
		go func() {
			defer group.Done()
			for item := range queue {
				work(item)
			}
		}()
	}
	for _, item := range items {
		queue <- item
	}
	close(queue)
	group.Wait()
}
