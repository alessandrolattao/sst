package golang

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/sst/sst/v3/internal/fs"
	"github.com/sst/sst/v3/pkg/flag"
	"github.com/sst/sst/v3/pkg/process"
	"github.com/sst/sst/v3/pkg/runtime"
)

// Runtime implements [runtime.Runtime] for Go-based Lambda functions.
// It builds each handler with `go build` and tracks the per-handler
// import graph so [Runtime.ShouldRebuild] only fires for files that
// actually compile into the handler's binary.
type Runtime struct {
	// concurrency caps how many `go build` processes run at once. Each
	// build is an external process that itself uses every core it can, so
	// an unbounded fan-out over a few hundred handlers would thrash a CI
	// runner's CPU and memory. Mirrors the node and python runtimes.
	concurrency        *semaphore.Weighted
	mut                sync.RWMutex
	files              map[string]map[string]struct{}
	pkgDirs            map[string]map[string]struct{}
	gomodPaths         map[string]string
	gomodcacheMut      sync.Mutex
	gomodcache         string
	gomodcacheResolved bool
	// gomodcacheOverride is a test seam set at construction time and
	// never mutated afterwards, so it can be read without the mutex.
	gomodcacheOverride string
	// signatures of the deploy builds, one batch per module, see signature.go
	signedMut sync.Mutex
	signed    map[string]*signedModule
}

// New returns a Runtime with empty per-function state.
// parseConcurrency reads a build concurrency limit, falling back to the default
// when the value is unusable. A zero or negative limit is floored to 1 rather
// than handed to semaphore.NewWeighted, where it would block the first Acquire
// forever; a value that does not parse keeps the default, since silently
// serializing every build over a typo is its own kind of failure.
func parseConcurrency(name string, raw string, fallback int64) int64 {
	weight, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		slog.Warn("ignoring unparsable build concurrency", "var", name, "value", raw, "using", fallback)
		return fallback
	}
	if weight < 1 {
		return 1
	}
	return weight
}

func New() *Runtime {
	weight := int64(4)
	if raw := flag.SST_BUILD_CONCURRENCY_FUNCTION; raw != "" {
		weight = parseConcurrency("SST_BUILD_CONCURRENCY_FUNCTION", raw, weight)
	} else if raw := flag.SST_BUILD_CONCURRENCY; raw != "" {
		weight = parseConcurrency("SST_BUILD_CONCURRENCY", raw, weight)
	}

	return &Runtime{
		concurrency: semaphore.NewWeighted(weight),
		files:       map[string]map[string]struct{}{},
		pkgDirs:     map[string]map[string]struct{}{},
		gomodPaths:  map[string]string{},
	}
}

// Match reports whether this Runtime handles functions declared with
// `runtime: "go"`.
func (r *Runtime) Match(runtime string) bool {
	return runtime == "go"
}

// Properties is the runtime-specific configuration block in the SST
// component output for a Go function.
type Properties struct {
	Architecture string `json:"architecture"`
}

func goarchFromArchitecture(arch string) string {
	if arch == "arm64" {
		return "arm64"
	}
	return "amd64"
}

// Build compiles the handler with `go build` and captures its
// transitive import graph for use by ShouldRebuild. A failed compile is
// returned as a non-nil BuildOutput with errors; a failed graph capture
// is logged and disables ShouldRebuild for that function until the
// next successful build.
func (r *Runtime) Build(ctx context.Context, input *runtime.BuildInput) (*runtime.BuildOutput, error) {
	if err := r.concurrency.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer r.concurrency.Release(1)
	// After the semaphore: the Duration this reports is the compile, not the
	// wait for a slot behind a few hundred other handlers.
	start := time.Now()

	var properties Properties
	json.Unmarshal(input.Properties, &properties)

	gomod, err := fs.FindUp(input.Handler, "go.mod")
	if err != nil {
		return nil, err
	}
	root := filepath.Dir(gomod)
	src, _ := filepath.Rel(root, input.Handler)
	// `go build` takes a path that doesn't start with a dot for a package. A
	// handler that isn't on disk is one, such as the module's name.
	if fs.Exists(input.Handler) {
		src = "." + string(filepath.Separator) + src
	}
	out := filepath.Join(input.Out(), "bootstrap")
	args := []string{"build"}
	env := os.Environ()
	if !input.Dev {
		// -buildid= drops the Go build ID note. That note carries the action
		// ID, a hash of every source file that fed the build, including the
		// ones the linker then discards as unreachable. A monorepo where one
		// package is imported by hundreds of handlers pays for that: touching
		// a single file in it changes the note in every binary, while the
		// linked code stays byte-identical. The deploy then re-uploads every
		// handler and updates every Function, for no change at all.
		//
		// Without the note two builds differ if and only if the program
		// differs, which is what the caller actually asked about. The
		// remaining reproducibility inputs are -buildvcs=false, set below, and
		// the caller's: -trimpath via GOFLAGS, plus a stable toolchain version.
		//
		// Nothing here reads the note back. It exists so `go` can skip work on
		// *installed* artifacts; these are built into a temp dir, zipped, and
		// never consulted by `go` again. The on-disk build cache is keyed
		// separately and is unaffected: compile steps still hit it.
		args = append(args, "-ldflags", deployLdflags)
		// no revision or commit time in the binary, or every commit changes it
		args = append(args, deployBuildvcs)
		env = deployEnv(env, properties.Architecture)
	}
	args = append(args, "-o", out, src)
	cmd := process.Command("go", args...)
	cmd.Dir = root
	cmd.Env = env
	slog.Debug("running go build", "cmd", cmd.Args)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return &runtime.BuildOutput{
			Errors: []string{string(output)},
		}, nil
	}

	absRoot, _ := filepath.Abs(root)
	absGomod, _ := filepath.Abs(gomod)

	// The import graph exists only to answer ShouldRebuild, and the only
	// callers of that are the dev file watchers. A deploy build is one-shot,
	// so capturing the graph there runs `go list -deps` -- which costs about
	// as much as the build itself -- for a result nobody ever reads.
	var (
		deps   capturedDeps
		depErr error
	)
	if input.Dev {
		deps, depErr = r.captureDeps(ctx, absRoot, src, env)

		r.mut.Lock()
		r.gomodPaths[input.FunctionID] = absGomod
		// On capture failure keep the previous graph (if any): the next file
		// edit on a still-tracked file should still rebuild correctly. A
		// successful build below replaces it; until then we degrade
		// gracefully rather than disabling rebuild detection entirely.
		if depErr == nil {
			r.files[input.FunctionID] = deps.files
			r.pkgDirs[input.FunctionID] = deps.pkgDirs
		}
		r.mut.Unlock()
	}

	if depErr != nil {
		slog.Warn("failed to capture go deps; keeping previous graph for rebuild detection",
			"fn", input.FunctionID,
			"err", depErr,
			"root", absRoot,
			"src", src,
			"goflags", os.Getenv("GOFLAGS"),
			"gomodcache", r.resolveGoModCache(ctx, env),
		)
	}

	return &runtime.BuildOutput{
		Handler:    "bootstrap",
		Sourcemaps: []string{},
		Errors:     []string{},
		Out:        root,
		Duration:   time.Since(start),
	}, nil
}

// Run starts the previously-built handler binary as a worker.
func (r *Runtime) Run(ctx context.Context, input *runtime.RunInput) (runtime.Worker, error) {
	cmd := process.Command(
		filepath.Join(input.Build.Out, input.Build.Handler),
	)
	slog.Info("running go run", "workerID", input.WorkerID)
	cmd.Env = input.Env
	cmd.Env = append(cmd.Env, "AWS_LAMBDA_RUNTIME_API="+input.Server)
	cmd.Dir = input.Build.Out
	worker, err := process.StartWorker(cmd)
	if err != nil {
		return nil, err
	}
	return worker, nil
}

func (r *Runtime) ValidateHandler(input *runtime.BuildInput) error {
	// A custom bundle is a prebuilt artifact directory. The go handler is a
	// module path that Build resolves directly (never relative to the bundle),
	// so there is nothing bundle-relative to validate here.
	if input.Bundle != "" {
		return nil
	}
	// Mirror Build's handler resolution exactly: it finds go.mod above the
	// handler and does not require the handler itself to be a directory, so a
	// module-name or single-file handler that Build accepts isn't rejected here.
	_, err := fs.FindUp(input.Handler, "go.mod")
	if err != nil {
		return fmt.Errorf("handler not found: could not find go.mod for handler %v", input.Handler)
	}
	return nil
}

// ShouldRebuild reports whether a file change must trigger a rebuild
// of the given Lambda. Fires when the file is in the handler's
// captured import graph (covers .go, cgo and //go:embed assets), when
// it is the handler's go.mod/go.sum (those shift the resolved
// dependency set), or when it is a new .go file inside a directory
// that already belongs to the captured graph (e.g. a util.go just
// added to a tracked package).
func (r *Runtime) ShouldRebuild(functionID string, file string) bool {
	r.mut.RLock()
	files, ok := r.files[functionID]
	pkgDirs := r.pkgDirs[functionID]
	gomod := r.gomodPaths[functionID]
	r.mut.RUnlock()
	if !ok {
		return false
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return false
	}
	if _, found := files[abs]; found {
		slog.Info("rebuilding go function", "fn", functionID, "file", abs, "reason", "file_in_graph")
		return true
	}
	if gomod != "" {
		gomodDir := filepath.Dir(gomod)
		if abs == gomod || abs == filepath.Join(gomodDir, "go.sum") {
			slog.Info("rebuilding go function", "fn", functionID, "file", abs, "reason", "gomod_change")
			return true
		}
	}
	if strings.HasSuffix(abs, ".go") {
		for dir := range pkgDirs {
			if isUnderDir(abs, dir) {
				slog.Info("rebuilding go function", "fn", functionID, "file", abs, "reason", "new_file_in_pkg")
				return true
			}
		}
	}
	return false
}

// capturedDeps holds the result of a single captureDeps run: the set
// of source files that compile into the handler's binary, plus the
// set of package directories those files live in (used to detect new
// files added to an already-tracked package between Builds).
type capturedDeps struct {
	files   map[string]struct{}
	pkgDirs map[string]struct{}
}

func (r *Runtime) captureDeps(ctx context.Context, root, src string, env []string) (capturedDeps, error) {
	gomodcache := r.resolveGoModCache(ctx, env)
	cmd := process.CommandContext(ctx, "go", "list", "-deps", "-json", src)
	cmd.Dir = root
	cmd.Env = env
	// Read as it comes rather than collected with Output: the process package
	// keeps every command it starts, and with it whatever buffer the command
	// wrote into, and this output is megabytes for a handler with many deps.
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return capturedDeps{}, err
	}
	if err := cmd.Start(); err != nil {
		return capturedDeps{}, err
	}
	deps, parseErr := parseGoListOutput(stdout, gomodcache)
	if parseErr != nil {
		// nothing reads the rest, so stop it rather than wait on a full pipe
		process.Kill(cmd.Process)
	}
	waitErr := cmd.Wait()
	if parseErr != nil {
		return capturedDeps{}, parseErr
	}
	if waitErr != nil {
		return capturedDeps{}, waitErr
	}
	return deps, nil
}

func parseGoListOutput(r io.Reader, gomodcache string) (capturedDeps, error) {
	// Field names match `go list -json` output. Tagged explicitly so a rename
	// here cannot silently stop matching what the go tool emits.
	type pkgInfo struct {
		Standard   bool     `json:"Standard"`
		Goroot     bool     `json:"Goroot"`
		Dir        string   `json:"Dir"`
		GoFiles    []string `json:"GoFiles"`
		CgoFiles   []string `json:"CgoFiles"`
		EmbedFiles []string `json:"EmbedFiles"`
	}

	deps := capturedDeps{
		files:   make(map[string]struct{}),
		pkgDirs: make(map[string]struct{}),
	}
	dec := json.NewDecoder(r)
	for {
		var p pkgInfo
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			return capturedDeps{}, err
		}
		if p.Standard || p.Goroot {
			continue
		}
		if gomodcache != "" && isUnderDir(p.Dir, gomodcache) {
			continue
		}
		deps.pkgDirs[p.Dir] = struct{}{}
		all := make([]string, 0, len(p.GoFiles)+len(p.CgoFiles)+len(p.EmbedFiles))
		all = append(all, p.GoFiles...)
		all = append(all, p.CgoFiles...)
		all = append(all, p.EmbedFiles...)
		for _, name := range all {
			deps.files[filepath.Join(p.Dir, name)] = struct{}{}
		}
	}
	return deps, nil
}

func (r *Runtime) resolveGoModCache(ctx context.Context, env []string) string {
	if r.gomodcacheOverride != "" {
		return r.gomodcacheOverride
	}
	r.gomodcacheMut.Lock()
	defer r.gomodcacheMut.Unlock()
	if r.gomodcacheResolved {
		return r.gomodcache
	}
	cmd := process.CommandContext(ctx, "go", "env", "GOMODCACHE")
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		slog.Warn("failed to resolve GOMODCACHE; will retry on next build", "err", err)
		return ""
	}
	r.gomodcache = strings.TrimSpace(string(out))
	r.gomodcacheResolved = true
	return r.gomodcache
}

func isUnderDir(path, dir string) bool {
	cleanPath := filepath.Clean(path)
	cleanDir := filepath.Clean(dir)
	if cleanPath == cleanDir {
		return true
	}
	rel, err := filepath.Rel(cleanDir, cleanPath)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
