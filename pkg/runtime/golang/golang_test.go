package golang

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sync/semaphore"

	"github.com/sst/sst/v3/pkg/flag"
	"github.com/sst/sst/v3/pkg/runtime"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	// no global or system git config, so a signing key or a template dir can't get in the way
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// A Go function built at two different commits must be the same binary, or the
// zip changes and the next deploy uploads new code for a function nobody touched.
func TestBuildDoesNotDependOnTheCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	// an ambient GOFLAGS=-buildvcs=false would make this pass without the fix
	t.Setenv("GOFLAGS", "")
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/fn\n\ngo 1.21\n")
	write("main.go", "package main\n\nfunc main() { println(\"hello\") }\n")
	git(t, dir, "init", "-q")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "first")

	input := &runtime.BuildInput{
		CfgPath:    filepath.Join(dir, "sst.config.ts"),
		FunctionID: "fn",
		Handler:    dir,
		Runtime:    "go",
		Properties: json.RawMessage(`{}`),
	}
	build := func() [32]byte {
		t.Helper()
		if err := os.MkdirAll(input.Out(), 0755); err != nil {
			t.Fatal(err)
		}
		output, err := New().Build(context.Background(), input)
		if err != nil {
			t.Fatal(err)
		}
		if len(output.Errors) > 0 {
			t.Fatal(output.Errors)
		}
		data, err := os.ReadFile(filepath.Join(input.Out(), "bootstrap"))
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(data)
	}

	first := build()
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "second")
	second := build()
	if first != second {
		t.Fatal("the binary changed with the commit, want the same bytes")
	}
}

func absPath(parts ...string) string {
	return string(filepath.Separator) + filepath.Join(parts...)
}

func TestProperties_JSONFieldName(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    string
	}{
		{"arm64", `{"architecture": "arm64"}`, "arm64"},
		{"x86_64", `{"architecture": "x86_64"}`, "x86_64"},
		{"empty", `{}`, ""},
		{"extra fields ignored", `{"architecture": "arm64", "memory": 512}`, "arm64"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got Properties
			if err := json.Unmarshal([]byte(tt.payload), &got); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			if got.Architecture != tt.want {
				t.Errorf("Architecture = %q, want %q", got.Architecture, tt.want)
			}
		})
	}
}

func TestGoarchFromArchitecture(t *testing.T) {
	tests := []struct {
		arch string
		want string
	}{
		{"arm64", "arm64"},
		{"x86_64", "amd64"},
		{"", "amd64"},
		{"unknown-arch", "amd64"},
	}
	for _, tt := range tests {
		t.Run(tt.arch, func(t *testing.T) {
			t.Parallel()
			if got := goarchFromArchitecture(tt.arch); got != tt.want {
				t.Errorf("goarchFromArchitecture(%q) = %q, want %q", tt.arch, got, tt.want)
			}
		})
	}
}

func TestShouldRebuild_UntrackedFiles(t *testing.T) {
	t.Parallel()
	r := New()
	r.files["fn"] = map[string]struct{}{absPath("abs", "path", "handler.go"): {}}
	r.gomodPaths["fn"] = absPath("abs", "path", "go.mod")

	// Files that are not in the captured graph and are not the
	// handler's go.mod/go.sum must not trigger a rebuild.
	tests := []struct {
		name string
		file string
	}{
		{"unrelated txt", absPath("abs", "path", "notes.txt")},
		{"unrelated md", absPath("abs", "path", "README.md")},
		{"editor backup", absPath("abs", "path", "handler.go.bak")},
		{"no extension", absPath("abs", "path", "handler")},
		// HasSuffix is case-sensitive — ".GO" is not ".go", but the
		// graph lookup is exact, so it doesn't match anyway.
		{"uppercase extension", absPath("abs", "path", "handler.GO")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if r.ShouldRebuild("fn", tt.file) {
				t.Errorf("expected false for untracked file %q", tt.file)
			}
		})
	}
}

func TestShouldRebuild_EmbedAssetInGraph(t *testing.T) {
	t.Parallel()
	r := New()
	dir := t.TempDir()
	asset := filepath.Join(dir, "template.html")
	r.files["fn"] = map[string]struct{}{asset: {}}

	// //go:embed assets are captured by parseGoListOutput as part of
	// the file set even though they are not .go sources. Editing them
	// must trigger a rebuild because they compile into the binary.
	if !r.ShouldRebuild("fn", asset) {
		t.Errorf("expected true for tracked embed asset: %s", asset)
	}
}

func TestShouldRebuild_GoModAndGoSum(t *testing.T) {
	t.Parallel()
	r := New()
	dir := t.TempDir()
	gomod := filepath.Join(dir, "go.mod")
	gosum := filepath.Join(dir, "go.sum")
	mustWriteFile(t, gomod, "module example.test\n\ngo 1.22\n")

	r.files["fn"] = map[string]struct{}{filepath.Join(dir, "main.go"): {}}
	r.gomodPaths["fn"] = gomod

	// go.mod and go.sum changes shift the resolved dependency set, so
	// they must trigger a rebuild even though they are not in the file
	// graph (which only contains .go/cgo/embed sources).
	if !r.ShouldRebuild("fn", gomod) {
		t.Errorf("expected true for handler's go.mod: %s", gomod)
	}
	if !r.ShouldRebuild("fn", gosum) {
		t.Errorf("expected true for handler's go.sum: %s", gosum)
	}
}

func TestShouldRebuild_OtherHandlersGoModIgnored(t *testing.T) {
	t.Parallel()
	r := New()
	dirA := t.TempDir()
	dirB := t.TempDir()
	r.files["a"] = map[string]struct{}{filepath.Join(dirA, "main.go"): {}}
	r.gomodPaths["a"] = filepath.Join(dirA, "go.mod")
	r.files["b"] = map[string]struct{}{filepath.Join(dirB, "main.go"): {}}
	r.gomodPaths["b"] = filepath.Join(dirB, "go.mod")

	// Editing handler B's go.mod must not rebuild handler A — they
	// live in separate modules.
	if r.ShouldRebuild("a", filepath.Join(dirB, "go.mod")) {
		t.Errorf("expected false: handler A should ignore handler B's go.mod")
	}
}

func TestShouldRebuild_NewFileInTrackedPackage(t *testing.T) {
	t.Parallel()
	r := New()
	pkgDir := t.TempDir()
	existing := filepath.Join(pkgDir, "existing.go")
	added := filepath.Join(pkgDir, "added.go")

	r.files["fn"] = map[string]struct{}{existing: {}}
	r.pkgDirs["fn"] = map[string]struct{}{pkgDir: {}}

	// Editing a brand-new .go file inside a tracked package directory
	// must trigger a rebuild even though the file path itself is not
	// in the captured set yet — the next Build re-captures the graph.
	if !r.ShouldRebuild("fn", added) {
		t.Errorf("expected true for new .go file in tracked package dir: %s", added)
	}
}

func TestShouldRebuild_NewFileInUntrackedDir(t *testing.T) {
	t.Parallel()
	r := New()
	tracked := t.TempDir()
	other := t.TempDir()
	r.files["fn"] = map[string]struct{}{filepath.Join(tracked, "main.go"): {}}
	r.pkgDirs["fn"] = map[string]struct{}{tracked: {}}

	// A .go file in a directory the handler doesn't transitively
	// import must not trigger a rebuild.
	if r.ShouldRebuild("fn", filepath.Join(other, "stranger.go")) {
		t.Errorf("expected false for .go file in untracked directory")
	}
}

func TestShouldRebuild_NonGoFileInTrackedDirIgnored(t *testing.T) {
	t.Parallel()
	r := New()
	pkgDir := t.TempDir()
	r.files["fn"] = map[string]struct{}{filepath.Join(pkgDir, "main.go"): {}}
	r.pkgDirs["fn"] = map[string]struct{}{pkgDir: {}}

	// The "new file in tracked dir" fallback only applies to .go
	// files; an untracked non-go file inside a tracked package
	// (editor swap, log, build artifact) must not trigger a rebuild.
	if r.ShouldRebuild("fn", filepath.Join(pkgDir, "scratch.tmp")) {
		t.Errorf("expected false for non-.go file in tracked dir")
	}
}

func TestShouldRebuild_NoCapturedGraph(t *testing.T) {
	t.Parallel()
	r := New()
	if r.ShouldRebuild("fn", absPath("abs", "path", "handler.go")) {
		t.Error("expected false when no graph has been captured")
	}
}

func TestShouldRebuild_FileInGraph(t *testing.T) {
	t.Parallel()
	r := New()
	dir := t.TempDir()
	handler := filepath.Join(dir, "handler.go")
	r.files["fn"] = map[string]struct{}{handler: {}}

	if !r.ShouldRebuild("fn", handler) {
		t.Errorf("expected true for file in graph: %s", handler)
	}
}

func TestShouldRebuild_FileNotInGraph(t *testing.T) {
	t.Parallel()
	r := New()
	dir := t.TempDir()
	handler := filepath.Join(dir, "handler.go")
	other := filepath.Join(dir, "other.go")
	r.files["fn"] = map[string]struct{}{handler: {}}

	if r.ShouldRebuild("fn", other) {
		t.Errorf("expected false for file not in graph: %s", other)
	}
}

func TestShouldRebuild_RelativePathIsResolved(t *testing.T) {
	r := New()
	dir := t.TempDir()
	handler := filepath.Join(dir, "handler.go")
	mustWriteFile(t, handler, "package main\n")
	r.files["fn"] = map[string]struct{}{handler: {}}

	t.Chdir(dir)
	if !r.ShouldRebuild("fn", "handler.go") {
		t.Errorf("expected true for relative path \"handler.go\" with cwd=%s", dir)
	}
}

func TestRuntime_ConcurrentShouldRebuild(t *testing.T) {
	t.Parallel()
	r := New()
	dir := t.TempDir()
	handler := filepath.Join(dir, "handler.go")
	r.files["fn"] = map[string]struct{}{handler: {}}

	const goroutines = 50
	var wg sync.WaitGroup

	wg.Add(goroutines)
	for range goroutines {
		go func() {
			defer wg.Done()
			for range 100 {
				r.ShouldRebuild("fn", handler)
			}
		}()
	}

	wg.Add(goroutines)
	for i := range goroutines {
		go func(i int) {
			defer wg.Done()
			fn := "fn" + string(rune('A'+i%26))
			for range 50 {
				r.mut.Lock()
				r.files[fn] = map[string]struct{}{handler: {}}
				r.mut.Unlock()
			}
		}(i)
	}

	// Writer that hits the same key the readers query.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 100 {
			r.mut.Lock()
			r.files["fn"] = map[string]struct{}{handler: {}}
			r.mut.Unlock()
		}
	}()

	wg.Wait()
}

func TestIsUnderDir(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		path string
		dir  string
		want bool
	}{
		{"descendant", absPath("a", "b", "c"), absPath("a"), true},
		{"direct child", absPath("a", "b", "c"), absPath("a", "b"), true},
		{"identity", absPath("a", "b", "c"), absPath("a", "b", "c"), true},
		{"deeper than dir", absPath("a", "b", "c"), absPath("a", "b", "c", "d"), false},
		{"unrelated", absPath("a", "b", "c"), absPath("x"), false},
		{"prefix-only must not match", absPath("a", "b", "c"), absPath("a", "b", "cd"), false},
		{"trailing separator", absPath("a", "b", "c") + string(filepath.Separator), absPath("a", "b"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := isUnderDir(tt.path, tt.dir); got != tt.want {
				t.Errorf("isUnderDir(%q, %q) = %v, want %v", tt.path, tt.dir, got, tt.want)
			}
		})
	}
}

func TestParseGoListOutput_FiltersStdlibAndGOMODCACHE(t *testing.T) {
	t.Parallel()
	gomodcache := absPath("home", "user", "go", "pkg", "mod")
	localDir := absPath("repo", "services")
	stdlibDir := absPath("usr", "local", "go", "src", "fmt")
	modcacheDir := filepath.Join(gomodcache, "github.com", "foo", "bar@v1.0.0")
	siblingDir := absPath("workspace", "shared-replace")

	stream := strings.Join([]string{
		`{"Standard": false, "Goroot": false, "Dir": ` + jsonStr(localDir) + `, "GoFiles": ["main.go"]}`,
		`{"Standard": true,  "Goroot": true,  "Dir": ` + jsonStr(stdlibDir) + `, "GoFiles": ["print.go"]}`,
		`{"Standard": false, "Goroot": false, "Dir": ` + jsonStr(modcacheDir) + `, "GoFiles": ["lib.go"]}`,
		`{"Standard": false, "Goroot": false, "Dir": ` + jsonStr(siblingDir) + `, "GoFiles": ["replaced.go"]}`,
	}, "\n")

	deps, err := parseGoListOutput(strings.NewReader(stream), gomodcache)
	if err != nil {
		t.Fatalf("parseGoListOutput: %v", err)
	}

	wantKept := []string{
		filepath.Join(localDir, "main.go"),
		filepath.Join(siblingDir, "replaced.go"),
	}
	for _, want := range wantKept {
		if _, ok := deps.files[want]; !ok {
			t.Errorf("expected %q in files, got %v", want, keys(deps.files))
		}
	}
	wantDirs := []string{localDir, siblingDir}
	for _, want := range wantDirs {
		if _, ok := deps.pkgDirs[want]; !ok {
			t.Errorf("expected %q in pkgDirs, got %v", want, keys(deps.pkgDirs))
		}
	}
	for f := range deps.files {
		if strings.HasPrefix(f, gomodcache) {
			t.Errorf("module-cache file leaked into result: %s", f)
		}
		if strings.HasPrefix(f, stdlibDir) {
			t.Errorf("stdlib file leaked into result: %s", f)
		}
	}
	for d := range deps.pkgDirs {
		if strings.HasPrefix(d, gomodcache) {
			t.Errorf("module-cache dir leaked into pkgDirs: %s", d)
		}
		if strings.HasPrefix(d, stdlibDir) {
			t.Errorf("stdlib dir leaked into pkgDirs: %s", d)
		}
	}
}

func jsonStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// The build concurrency limit is read once at construction, so these
// cases drive it through the package-level flag vars rather than the
// environment (which is already captured by the time tests run).
func TestNew_BuildConcurrency(t *testing.T) {
	tests := []struct {
		name     string
		function string
		generic  string
		want     int64
	}{
		{"defaults to four", "", "", 4},
		{"function specific wins over generic", "8", "2", 8},
		{"falls back to the generic flag", "", "3", 3},
		{"zero degrades to serial", "0", "", 1},
		{"garbage keeps the default", "not-a-number", "", 4},
	}

	origFunction := flag.SST_BUILD_CONCURRENCY_FUNCTION
	origGeneric := flag.SST_BUILD_CONCURRENCY
	t.Cleanup(func() {
		flag.SST_BUILD_CONCURRENCY_FUNCTION = origFunction
		flag.SST_BUILD_CONCURRENCY = origGeneric
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flag.SST_BUILD_CONCURRENCY_FUNCTION = tt.function
			flag.SST_BUILD_CONCURRENCY = tt.generic

			r := New()

			// The semaphore does not expose its capacity, so probe it:
			// exactly `want` slots must be available, and no more.
			for i := int64(0); i < tt.want; i++ {
				if !r.concurrency.TryAcquire(1) {
					t.Fatalf("slot %d of %d unavailable", i+1, tt.want)
				}
			}
			if r.concurrency.TryAcquire(1) {
				t.Fatalf("acquired more than the %d permitted builds", tt.want)
			}
		})
	}
}

// A build that fails must hand its slot back, otherwise a handful of broken
// handlers permanently shrink the pool and eventually wedge every later build.
// FindUp returns an error well before anything expensive happens, so this
// exercises the error path without needing a toolchain.
func TestBuild_ReleasesSlotOnFailure(t *testing.T) {
	t.Parallel()

	r := &Runtime{
		concurrency: semaphore.NewWeighted(1),
		files:       map[string]map[string]struct{}{},
		pkgDirs:     map[string]map[string]struct{}{},
		gomodPaths:  map[string]string{},
	}

	// A directory with no go.mod anywhere above it.
	dir := t.TempDir()
	input := &runtime.BuildInput{FunctionID: "fn", Handler: dir}

	for i := range 3 {
		if _, err := r.Build(t.Context(), input); err == nil {
			t.Fatalf("build %d: expected failure for a handler with no go.mod", i+1)
		}
	}

	if !r.concurrency.TryAcquire(1) {
		t.Fatal("the single build slot was never released")
	}
}

// Acquire is the one place where this runtime deliberately differs from node
// and python: it propagates the context error instead of ignoring it, so a
// cancelled dev loop stops queueing builds instead of running them all.
func TestBuild_HonoursCancelledContext(t *testing.T) {
	t.Parallel()

	r := &Runtime{
		concurrency: semaphore.NewWeighted(1),
		files:       map[string]map[string]struct{}{},
		pkgDirs:     map[string]map[string]struct{}{},
		gomodPaths:  map[string]string{},
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := r.Build(ctx, &runtime.BuildInput{FunctionID: "fn", Handler: t.TempDir()}); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

// A handler is a path in its module or a package of it, and `go build` takes a
// path that doesn't start with a dot for a package.
func TestBuildFindsTheHandler(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/fn\n\ngo 1.21\n")
	write("main.go", "package main\n\nfunc main() {}\n")
	write("functions/api/main.go", "package main\n\nfunc main() {}\n")
	// as the docs have it: the go.mod's folder, then the module's name
	write("nested/go.mod", "module some_module\n\ngo 1.21\n")
	write("nested/main.go", "package main\n\nfunc main() {}\n")
	t.Chdir(dir)

	for _, handler := range []string{
		".",
		"main.go",
		"functions/api",
		"functions/api/main.go",
		filepath.Join(dir, "functions/api"),
		"example.com/fn/functions/api",
		"nested/some_module",
	} {
		t.Run(handler, func(t *testing.T) {
			input := &runtime.BuildInput{
				CfgPath:    filepath.Join(dir, "sst.config.ts"),
				FunctionID: "fn",
				Handler:    handler,
				Runtime:    "go",
				Properties: json.RawMessage(`{}`),
			}
			if err := os.MkdirAll(input.Out(), 0755); err != nil {
				t.Fatal(err)
			}
			output, err := New().Build(context.Background(), input)
			if err != nil {
				t.Fatal(err)
			}
			if len(output.Errors) > 0 {
				t.Fatal(output.Errors)
			}
		})
	}
}
