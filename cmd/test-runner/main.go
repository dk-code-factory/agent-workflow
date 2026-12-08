// Command test-runner schedules deterministic Go tests in isolated processes.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

const prfixPackage = "./pkg/prfix"
const workflowPackage = "./pkg/workflows"
const clirunnerPackage = "./pkg/clirunner"

type options struct {
	pkg, suite, report, testExec, dedicatedTest                       string
	shard, shards, workflowShards, prfixShards, clirunnerShards, jobs int
	all, list, cache                                                  bool
}

func parseOptions(args []string, stderr io.Writer) (options, error) {
	o := options{}
	f := flag.NewFlagSet("test-runner", flag.ContinueOnError)
	f.SetOutput(stderr)
	f.StringVar(&o.pkg, "package", prfixPackage, "package to shard")
	f.StringVar(&o.suite, "suite", "", "repository suite: all, core, support, or native")
	f.IntVar(&o.shard, "shard", -1, "zero-based shard index")
	f.IntVar(&o.shards, "shards", 0, "number of package shards")
	f.IntVar(&o.workflowShards, "workflow-shards", 4, "workflow shards in repository suites")
	f.IntVar(&o.prfixShards, "prfix-shards", 4, "PR-fix shards in the all suite")
	f.IntVar(&o.clirunnerShards, "clirunner-shards", 2, "CLI runner shards in repository suites")
	f.IntVar(&o.jobs, "jobs", 4, "maximum concurrent go test processes")
	f.BoolVar(&o.all, "all", false, "run every package shard")
	f.BoolVar(&o.list, "list", false, "print selections without executing tests")
	f.BoolVar(&o.cache, "cache", false, "allow successful Go test-result reuse")
	f.StringVar(&o.report, "report", "", "write top-level timings for one executing shard")
	f.StringVar(&o.testExec, "exec", "", "test execution wrapper, as accepted by go test -exec")
	f.StringVar(&o.dedicatedTest, "dedicated-test", "", "workflow test reserved alone on shard zero; use consistently on every shard")
	if err := f.Parse(args); err != nil {
		return o, err
	}
	seen := map[string]bool{}
	f.Visit(func(f *flag.Flag) { seen[f.Name] = true })
	if f.NArg() != 0 || o.jobs < 1 {
		return o, errors.New("unexpected arguments or nonpositive --jobs")
	}
	if o.suite != "" {
		if !slices.Contains([]string{"all", "core", "support", "native"}, o.suite) ||
			seen["package"] || seen["shard"] || seen["shards"] || o.all || o.report != "" ||
			o.workflowShards < 1 || o.prfixShards < 1 || o.clirunnerShards < 1 {
			return o, errors.New("--suite requires all, core, support, or native and cannot select package shards or reports")
		}
	} else if !slices.Contains([]string{prfixPackage, workflowPackage, clirunnerPackage}, o.pkg) ||
		o.all == seen["shard"] || o.shards < 1 || (!o.all && (o.shard < 0 || o.shard >= o.shards)) {
		return o, errors.New("select --all or a valid --shard, with --shards and a supported --package")
	}
	if o.report != "" && (o.cache || o.all || o.list) {
		return o, errors.New("--report requires a fresh executing --shard; omit --cache, --all and --list")
	}
	if o.dedicatedTest != "" && (o.suite != "" || o.pkg != workflowPackage || !testName.MatchString(o.dedicatedTest) || o.shards < 2) {
		return o, errors.New("--dedicated-test requires a workflow package partition with at least two shards and a valid test name")
	}
	return o, nil
}

func repositoryRoot(dir string) (string, error) {
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("cannot find repository go.mod")
		}
		dir = parent
	}
}

var testName = regexp.MustCompile(`^(Test|Example|Fuzz)\w*$`)

// Only the twenty decoder matrix parts and the marker checkpoint matrix omit
// the race detector. These comparisons are serial and own their inputs.
// Concurrent decoder/cache tests and full engine fixtures retain it.
// New names, including new differential tests, default to race instrumentation.
var checkpointDecoderUnitName = regexp.MustCompile(`^TestCheckpointDecoderDifferential(V[12]Small|V2Repeated64(Output256KiB)?|V1Repeated64(Output256KiB)?Part[0-7])$`)

func serialCheckpointUnit(name string) bool {
	return name == "TestRunMarkerCarryCheckpoint10dd" || checkpointDecoderUnitName.MatchString(name)
}

func workflowDecoderTest(name string) bool {
	return strings.HasPrefix(name, "TestCheckpointDecoderDifferential") || serialCheckpointUnit(name)
}

func checkpointDecoderUnitTask(t task) bool {
	if t.Package != workflowPackage || len(t.Tests) == 0 {
		return false
	}
	for _, name := range t.Tests {
		if !serialCheckpointUnit(name) {
			return false
		}
	}
	return true
}

func parseTests(output string) ([]string, error) {
	names := []string{}
	seen := map[string]bool{}
	for _, line := range strings.Split(output, "\n") {
		if testName.MatchString(line) {
			if seen[line] {
				return nil, fmt.Errorf("duplicate discovered test %s", line)
			}
			seen[line] = true
			names = append(names, line)
		} else if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "ok ") && !strings.HasPrefix(line, "? ") {
			return nil, fmt.Errorf("unexpected Go test discovery output: %s", line)
		}
	}
	if len(names) == 0 {
		return nil, errors.New("Go test discovery returned no tests")
	}
	slices.Sort(names)
	return names, nil
}

func loadDurations(path, pkg string) (map[string]float64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var inventory struct {
		Packages map[string]map[string]float64 `json:"packages"`
	}
	if err := json.Unmarshal(data, &inventory); err != nil {
		return nil, err
	}
	durations, ok := inventory.Packages[pkg]
	if !ok || durations == nil {
		return nil, fmt.Errorf("race timing inventory must contain %s", pkg)
	}
	for name, seconds := range durations {
		if seconds <= 0 || math.IsInf(seconds, 0) || math.IsNaN(seconds) {
			return nil, fmt.Errorf("race timing for %s must be finite positive seconds", name)
		}
	}
	return durations, nil
}

func loadPackageDurations(path string) (map[string]float64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var inventory struct {
		Packages map[string]float64 `json:"packages"`
	}
	if err := json.Unmarshal(data, &inventory); err != nil {
		return nil, err
	}
	if inventory.Packages == nil {
		return nil, errors.New("package timing inventory must contain packages")
	}
	for name, seconds := range inventory.Packages {
		if seconds <= 0 || math.IsInf(seconds, 0) || math.IsNaN(seconds) {
			return nil, fmt.Errorf("package timing for %s must be finite positive seconds", name)
		}
	}
	return inventory.Packages, nil
}

func partition(names []string, shards int, durations map[string]float64) ([][]string, error) {
	return partitionPhases(names, shards, 1, durations)
}

func workflowFixtureWorkers(int) int {
	// Fixtures may build a stock CLI or launch helpers within their original
	// deadlines. Give one fixture batch the runner; decoders use a separate pool.
	return 1
}

// Workflow shards run bounded fixture batches followed by a decoder phase.
// Balance the longest batch in each phase, rather than summing overlapping
// work. A single worker retains ordinary longest-first partitioning.
func partitionPhases(names []string, shards, workers int, durations map[string]float64) ([][]string, error) {
	if shards < 1 || shards > len(names) {
		return nil, errors.New("every shard must contain at least one test")
	}
	if workers < 1 {
		return nil, errors.New("phase workers must be positive")
	}
	workers = min(workers, len(names))
	ordered := slices.Clone(names)
	cost := func(name string) float64 {
		if v, ok := durations[name]; ok {
			return v
		}
		return 1
	}
	slices.SortFunc(ordered, func(a, b string) int {
		if cost(a) > cost(b) {
			return -1
		}
		if cost(a) < cost(b) {
			return 1
		}
		return strings.Compare(a, b)
	})
	groups := make([][]string, shards)
	loads := make([][2][]float64, shards)
	for i := range loads {
		loads[i][0] = make([]float64, workflowFixtureWorkers(workers))
		loads[i][1] = make([]float64, workers)
	}
	phase := func(name string) int {
		if workflowDecoderTest(name) {
			return 1
		}
		return 0
	}
	estimate := func(i int, name string) (float64, int) {
		selectedPhase := phase(name)
		slot := 0
		for j := 1; j < len(loads[i][selectedPhase]); j++ {
			if loads[i][selectedPhase][j] < loads[i][selectedPhase][slot] {
				slot = j
			}
		}
		wall := 0.0
		for p, batches := range loads[i] {
			peak := 0.0
			for j, load := range batches {
				if p == selectedPhase && j == slot {
					load += cost(name)
				}
				peak = max(peak, load)
			}
			wall += peak
		}
		return wall, slot
	}
	for index, name := range ordered {
		selected := index
		// Seed every shard before overlapping work can make an occupied
		// shard tie an empty one. No mandatory shard may be empty.
		if index >= shards {
			selected = 0
			best, _ := estimate(selected, name)
			for i := 1; i < shards; i++ {
				if next, _ := estimate(i, name); next < best {
					selected, best = i, next
				}
			}
		}
		groups[selected] = append(groups[selected], name)
		_, slot := estimate(selected, name)
		loads[selected][phase(name)][slot] += cost(name)
	}
	for _, group := range groups {
		slices.Sort(group)
	}
	return groups, nil
}

func runPattern(names []string) string {
	escaped := make([]string, len(names))
	for i, name := range names {
		escaped[i] = regexp.QuoteMeta(name)
	}
	return "^(" + strings.Join(escaped, "|") + ")$"
}

func partitionWorkflow(names []string, shards, workers int, durations map[string]float64, dedicated string) ([][]string, error) {
	if dedicated == "" {
		return partitionPhases(names, shards, workers, durations)
	}
	if shards < 2 || !slices.Contains(names, dedicated) {
		return nil, errors.New("dedicated workflow test must exist and leave at least one ordinary shard")
	}
	remaining := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return name == dedicated })
	groups, err := partitionPhases(remaining, shards-1, workers, durations)
	if err != nil {
		return nil, err
	}
	return append([][]string{{dedicated}}, groups...), nil
}

type task struct {
	Package string   `json:"package"`
	Tests   []string `json:"tests,omitempty"`
}

type lockedWriter struct {
	mu     sync.Mutex
	writer io.Writer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writer.Write(p)
}

type runner struct {
	root           string
	testExec       string
	stdout, stderr io.Writer
	// env is nil for execution; discovery alone overrides GORACE.
	execute func(context.Context, []string, []string, io.Writer) int
}

func (r *runner) command(ctx context.Context, args, env []string, stdout io.Writer) int {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = r.root, env, stdout, r.stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() > 0 {
			return exit.ExitCode()
		}
		fmt.Fprintln(r.stderr, err)
		return 1
	}
	return 0
}

func (r *runner) discover(ctx context.Context, pkg string, shards, workers int, dedicated string) ([][]string, error) {
	var output bytes.Buffer
	env := []string{}
	for _, item := range os.Environ() {
		if !strings.HasPrefix(item, "GORACE=") {
			env = append(env, item)
		}
	}
	env = append(env, "GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
	if code := r.execute(ctx, []string{"test", "-race", pkg, "-list", "^(Test|Example|Fuzz)"}, env, &output); code != 0 {
		return nil, fmt.Errorf("test discovery failed for %s (exit %d): %s", pkg, code, output.String())
	}
	names, err := parseTests(output.String())
	if err != nil {
		return nil, err
	}
	durations, err := loadDurations(filepath.Join(r.root, "scripts", "race-test-durations.json"), pkg)
	if err != nil {
		return nil, err
	}
	if pkg == workflowPackage {
		return partitionWorkflow(names, shards, workers, durations, dedicated)
	}
	return partition(names, shards, durations)
}

func (r *runner) plan(ctx context.Context, o options) ([]task, error) {
	tasks := []task{}
	add := func(pkg string, count int) error {
		groups, err := r.discover(ctx, pkg, count, o.jobs, o.dedicatedTest)
		if err != nil {
			return err
		}
		for i, group := range groups {
			if o.suite != "" || o.all || i == o.shard {
				tasks = append(tasks, task{pkg, group})
			}
		}
		return nil
	}
	if o.suite == "" {
		if err := add(o.pkg, o.shards); err != nil {
			return nil, err
		}
		return tasks, nil
	}
	var output bytes.Buffer
	if code := r.execute(ctx, []string{"list", "./..."}, nil, &output); code != 0 {
		return nil, fmt.Errorf("package discovery failed (exit %d): %s", code, output.String())
	}
	for _, pkg := range strings.Fields(output.String()) {
		if strings.HasSuffix(pkg, "/pkg/prfix") || strings.HasSuffix(pkg, "/pkg/workflows") || strings.HasSuffix(pkg, "/pkg/clirunner") {
			continue
		}
		tasks = append(tasks, task{Package: pkg})
	}
	if len(tasks) == 0 {
		return nil, errors.New("no supporting Go packages discovered")
	}
	durations, err := loadPackageDurations(filepath.Join(r.root, "scripts", "package-test-durations.json"))
	if err != nil {
		return nil, err
	}
	// Start slow supporting packages while other suites are admitted below.
	// Discovery owns coverage; an unmeasured package still runs with weight 1.
	cost := func(pkg string) float64 {
		if seconds, ok := durations[pkg]; ok {
			return seconds
		}
		return 1
	}
	slices.SortFunc(tasks, func(a, b task) int {
		if cost(a.Package) > cost(b.Package) {
			return -1
		}
		if cost(a.Package) < cost(b.Package) {
			return 1
		}
		return strings.Compare(a.Package, b.Package)
	})
	supportCount := len(tasks)
	if o.suite != "native" {
		if err := add(clirunnerPackage, o.clirunnerShards); err != nil {
			return nil, err
		}
	}
	clirunnerEnd := len(tasks)
	if o.suite == "all" || o.suite == "core" {
		if err := add(workflowPackage, o.workflowShards); err != nil {
			return nil, err
		}
	}
	if o.suite == "all" {
		if err := add(prfixPackage, o.prfixShards); err != nil {
			return nil, err
		}
	}
	workflowEnd := len(tasks)
	if o.suite == "all" {
		workflowEnd -= o.prfixShards
	}
	// Admit work from each suite immediately instead of draining all supporting
	// packages before the long workflow and PR-fix shards can start.
	groups := [][]task{tasks[:supportCount], tasks[supportCount:clirunnerEnd], tasks[clirunnerEnd:workflowEnd], tasks[workflowEnd:]}
	interleaved := make([]task, 0, len(tasks))
	for i := 0; len(interleaved) < len(tasks); i++ {
		for _, group := range groups {
			if i < len(group) {
				interleaved = append(interleaved, group[i])
			}
		}
	}
	return interleaved, nil
}

type result struct {
	Action  string  `json:"action"`
	Elapsed float64 `json:"elapsed"`
	Mode    string  `json:"mode"`
}
type timingReport struct {
	Package    string            `json:"package"`
	Platform   string            `json:"platform"`
	Selected   []string          `json:"selected"`
	Results    map[string]result `json:"results"`
	Returncode int               `json:"returncode"`
}

func (r *runner) testArgs(t task, cache bool) []string {
	timeout := "90m"
	if t.Package == workflowPackage {
		timeout = "120m"
	} else if t.Package == prfixPackage {
		timeout = "60m"
	}
	args := []string{"test"}
	if checkpointDecoderUnitTask(t) {
		// Make the reported mode explicit even when GOFLAGS supplies -race.
		args = append(args, "-race=false")
	} else {
		args = append(args, "-race")
	}
	args = append(args, "-timeout", timeout, t.Package)
	if r.testExec != "" {
		args = append(args, "-exec", r.testExec)
	}
	if t.Package == prfixPackage {
		// Each parallel recovery fixture owns a separate instrumented process.
		args = append(args, "-parallel=2")
	}
	if strings.HasSuffix(t.Package, "/pkg/plugins") {
		// Plugin fixtures own separate stores but share the job's CPU and disk.
		args = append(args, "-parallel=4")
	}
	if len(t.Tests) != 0 {
		args = append(args, "-run", runPattern(t.Tests))
	}
	if !cache {
		args = append(args, "-count=1")
	}
	return args
}

func (r *runner) runTask(ctx context.Context, t task, cache bool, report string) int {
	if report == "" {
		return r.execute(ctx, r.testArgs(t, cache), nil, r.stdout)
	}
	return r.writeReport(r.runTimedTask(ctx, t, cache), report)
}

func (r *runner) runTimedTask(ctx context.Context, t task, cache bool) timingReport {
	args := append(r.testArgs(t, cache), "-json")
	mode := "unit"
	if slices.Contains(args, "-race") {
		mode = "race"
	}
	reader, writer := io.Pipe()
	status := make(chan int, 1)
	go func() { code := r.execute(ctx, args, nil, writer); writer.Close(); status <- code }()
	results := map[string]result{}
	malformed := false
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		var event struct {
			Action, Test, Output string
			Elapsed              float64
		}
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			malformed = true
			fmt.Fprintln(r.stdout, scanner.Text())
			continue
		}
		fmt.Fprint(r.stdout, event.Output)
		if event.Test != "" && !strings.Contains(event.Test, "/") && slices.Contains([]string{"pass", "skip", "fail"}, event.Action) {
			if _, exists := results[event.Test]; exists {
				malformed = true
			}
			results[event.Test] = result{Action: event.Action, Elapsed: event.Elapsed, Mode: mode}
		}
	}
	if err := scanner.Err(); err != nil {
		malformed = true
		fmt.Fprintln(r.stderr, err)
	}
	reader.Close()
	code := <-status
	if code == 0 {
		if len(results) != len(t.Tests) {
			malformed = true
		}
		for _, name := range t.Tests {
			if v, ok := results[name]; !ok || v.Action == "fail" {
				malformed = true
			}
		}
		if malformed {
			fmt.Fprintln(r.stderr, "race report does not account for every selected test")
			code = 1
		}
	}
	return timingReport{Package: t.Package, Platform: runtime.GOOS + "/" + runtime.GOARCH, Selected: t.Tests, Results: results, Returncode: code}
}

func (r *runner) writeReport(data timingReport, report string) int {
	code := data.Returncode
	encoded, _ := json.MarshalIndent(data, "", "  ")
	if err := os.MkdirAll(filepath.Dir(report), 0755); err != nil {
		fmt.Fprintln(r.stderr, err)
		code = 1
	} else if err := os.WriteFile(report, append(encoded, '\n'), 0644); err != nil {
		fmt.Fprintln(r.stderr, err)
		code = 1
	}
	data.Returncode = code
	compact, _ := json.Marshal(data)
	fmt.Fprintln(r.stdout, "RACE_TIMING_REPORT="+string(compact))
	return code
}

// Separate processes keep environment-mutating fixtures isolated while the
// selected CI shard uses its runner's CPU capacity. Only the aggregate report
// is published, with the original selection and every batch's actual results.
func (r *runner) runShard(ctx context.Context, selected task, jobs int, cache bool, report string) int {
	if len(selected.Tests) == 0 || (jobs == 1 && selected.Package != workflowPackage) {
		return r.runTask(ctx, selected, cache, report)
	}
	durations, err := loadDurations(filepath.Join(r.root, "scripts", "race-test-durations.json"), selected.Package)
	if err != nil {
		fmt.Fprintln(r.stderr, err)
		return 1
	}
	parallel := selected.Tests
	var exclusive []string
	if selected.Package == workflowPackage {
		parallel = nil
		for _, name := range selected.Tests {
			// Recovery fixtures launch helpers and need a smaller process
			// pool than the CPU-only decoder matrix. Keep the phases apart.
			if workflowDecoderTest(name) {
				parallel = append(parallel, name)
			} else {
				exclusive = append(exclusive, name)
			}
		}
	}
	var phases [][]task
	appendPhase := func(names []string, workers int) error {
		if len(names) == 0 {
			return nil
		}
		groups, err := partition(names, min(workers, len(names)), durations)
		if err != nil {
			return err
		}
		tasks := make([]task, len(groups))
		for i, tests := range groups {
			tasks[i] = task{selected.Package, tests}
		}
		phases = append(phases, tasks)
		return nil
	}
	if err := appendPhase(exclusive, workflowFixtureWorkers(jobs)); err != nil {
		fmt.Fprintln(r.stderr, err)
		return 1
	}
	if err := appendPhase(parallel, jobs); err != nil {
		fmt.Fprintln(r.stderr, err)
		return 1
	}
	data := timingReport{Package: selected.Package, Platform: runtime.GOOS + "/" + runtime.GOARCH, Selected: selected.Tests, Results: map[string]result{}}
	var mu sync.Mutex
	run := func(t task) int {
		if report == "" {
			return r.runTask(ctx, t, cache, "")
		}
		batch := r.runTimedTask(ctx, t, cache)
		mu.Lock()
		for name, result := range batch.Results {
			data.Results[name] = result
		}
		mu.Unlock()
		return batch.Returncode
	}
	code := 0
	for _, tasks := range phases {
		if status := runTasks(ctx, tasks, jobs, run); code == 0 {
			code = status
		}
	}
	if report == "" {
		return code
	}
	data.Returncode = code
	return r.writeReport(data, report)
}

func (r *runner) run(ctx context.Context, o options) int {
	r.testExec = o.testExec
	tasks, err := r.plan(ctx, o)
	if err != nil {
		fmt.Fprintln(r.stderr, err)
		return 1
	}
	if o.list {
		if err := json.NewEncoder(r.stdout).Encode(tasks); err != nil {
			fmt.Fprintln(r.stderr, err)
			return 1
		}
		return 0
	}
	if o.suite == "" && !o.all {
		selection := map[string]any{"shard": o.shard, "shards": o.shards, "tests": tasks[0].Tests}
		if err := json.NewEncoder(r.stdout).Encode(selection); err != nil {
			fmt.Fprintln(r.stderr, err)
			return 1
		}
		return r.runShard(ctx, tasks[0], o.jobs, o.cache, o.report)
	}
	return runTasks(ctx, tasks, o.jobs, func(t task) int {
		// The outer pool owns concurrency. Split each workflow shard into its
		// race and serial-codec phases without multiplying that process budget.
		if t.Package == workflowPackage {
			return r.runShard(ctx, t, 1, o.cache, o.report)
		}
		return r.runTask(ctx, t, o.cache, o.report)
	})
}

func runTasks(ctx context.Context, tasks []task, jobs int, run func(task) int) int {
	queue := make(chan int)
	codes := make([]int, len(tasks))
	var workers sync.WaitGroup
	for range min(jobs, len(tasks)) {
		workers.Go(func() {
			for i := range queue {
				if ctx.Err() != nil {
					codes[i] = 1
				} else {
					codes[i] = run(tasks[i])
				}
			}
		})
	}
	for i := range tasks {
		queue <- i
	}
	close(queue)
	workers.Wait()
	for _, code := range codes {
		if code != 0 {
			return code
		}
	}
	return 0
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	o, err := parseOptions(os.Args[1:], os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	root, err := repositoryRoot(cwd)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	r := &runner{root: root, stdout: &lockedWriter{writer: os.Stdout}, stderr: &lockedWriter{writer: os.Stderr}}
	r.execute = r.command
	os.Exit(r.run(ctx, o))
}
