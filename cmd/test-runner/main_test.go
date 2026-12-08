package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"gopkg.in/yaml.v3"
)

func TestDiscoveryAndShardCoverage(t *testing.T) {
	names, err := parseTests("TestZ\nExampleOutput\nFuzzInput\nTestA\nTestAA\nTestB\nTestC\nTestD\nTestE\nok  package 0.1s\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, count := range []int{1, 4, 8} {
		groups, err := partition(names, count, map[string]float64{"TestA": 100, "TestB": 100})
		if err != nil {
			t.Fatal(err)
		}
		var selected []string
		for _, group := range groups {
			if len(group) == 0 {
				t.Fatal("empty shard")
			}
			pattern := regexp.MustCompile(runPattern(group))
			for _, name := range names {
				if pattern.MatchString(name) != slices.Contains(group, name) {
					t.Fatalf("incorrect selection for %s", name)
				}
			}
			if pattern.MatchString("TestAExtra") {
				t.Fatal("unanchored selection")
			}
			selected = append(selected, group...)
		}
		slices.Sort(selected)
		if !slices.Equal(selected, names) {
			t.Fatalf("coverage differs: %v", selected)
		}
	}
	for _, output := range []string{"", "ok  package 0.1s\n", "TestA\nTestA\n", "TestA\nFAIL\n"} {
		if _, err := parseTests(output); err == nil {
			t.Fatalf("accepted discovery %q", output)
		}
	}
	for _, count := range []int{-1, 0, 2} {
		if _, err := partition([]string{"TestA"}, count, nil); err == nil {
			t.Fatalf("accepted %d shards", count)
		}
	}
}

func TestWeightedShardsAreStableAndIncludeNewTests(t *testing.T) {
	names := []string{"TestA", "TestB", "TestC", "TestD", "TestNew"}
	durations := map[string]float64{"TestA": 100, "TestB": 100, "TestC": 1, "TestD": 1}
	groups, err := partition(names, 2, durations)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"TestA", "TestC", "TestNew"}, {"TestB", "TestD"}}
	if !reflect.DeepEqual(groups, want) {
		t.Fatalf("groups %v, want %v", groups, want)
	}
	slices.Reverse(names)
	again, err := partition(names, 2, durations)
	if err != nil || !reflect.DeepEqual(groups, again) {
		t.Fatalf("unstable groups: %v %v", again, err)
	}
}

func TestWorkflowPartitionBalancesExclusiveAndConcurrentPhases(t *testing.T) {
	names := []string{"TestExclusiveA", "TestExclusiveB"}
	durations := map[string]float64{"TestExclusiveA": 300, "TestExclusiveB": 100}
	for i := range 4 {
		name := fmt.Sprintf("TestCheckpointDecoderDifferentialPart%d", i)
		names = append(names, name)
		durations[name] = 100
	}
	groups, err := partitionPhases(names, 2, 4, durations)
	if err != nil {
		t.Fatal(err)
	}
	// Four decoder processes cost one hundred seconds together. Putting any
	// beside the three-hundred-second exclusive test would extend the gate.
	if !slices.Equal(groups[0], []string{"TestExclusiveA"}) || len(groups[1]) != 5 {
		t.Fatalf("ignored phase overlap: %v", groups)
	}
	slices.Reverse(names)
	again, err := partitionPhases(names, 2, 4, durations)
	if err != nil || !reflect.DeepEqual(groups, again) {
		t.Fatalf("unstable phase partition: %v %v", again, err)
	}
	sequential, err := partitionPhases(names, 2, 1, durations)
	ordinary, _ := partition(names, 2, durations)
	if err != nil || !reflect.DeepEqual(sequential, ordinary) {
		t.Fatalf("single-worker partition changed: %v %v", sequential, err)
	}
	for _, workers := range []int{1, 4, 20} {
		groups, err := partitionPhases(names, len(names), workers, durations)
		if err != nil {
			t.Fatal(err)
		}
		var selected []string
		for _, group := range groups {
			if len(group) != 1 {
				t.Fatalf("empty or overlapping mandatory shard: %v", groups)
			}
			selected = append(selected, group...)
		}
		slices.Sort(selected)
		sorted := slices.Clone(names)
		slices.Sort(sorted)
		if !slices.Equal(selected, sorted) {
			t.Fatalf("coverage changed: %v", selected)
		}
	}
	if _, err := partitionPhases(names, 2, 0, durations); err == nil {
		t.Fatal("accepted zero phase workers")
	}
}

func TestWorkflowPartitionAccountsForOneFixtureBatch(t *testing.T) {
	groups, err := partitionPhases([]string{"TestFixtureA", "TestFixtureB", "TestFixtureC", "TestCheckpointDecoderDifferentialA", "TestCheckpointDecoderDifferentialB"}, 2, 4, map[string]float64{
		"TestFixtureA": 300, "TestFixtureB": 200, "TestFixtureC": 180,
		"TestCheckpointDecoderDifferentialA": 170, "TestCheckpointDecoderDifferentialB": 160,
	})
	if err != nil {
		t.Fatal(err)
	}
	// B and C run sequentially for 380 seconds. A and both concurrent decoders
	// cost 470 seconds, so the planner must not assume overlapping fixtures.
	want := [][]string{{"TestCheckpointDecoderDifferentialA", "TestCheckpointDecoderDifferentialB", "TestFixtureA"}, {"TestFixtureB", "TestFixtureC"}}
	if !reflect.DeepEqual(groups, want) {
		t.Fatalf("fixture work was overlapped in the phase estimate: %v", groups)
	}
}

func TestDedicatedWorkflowFixtureIsIsolatedRegardlessOfMeasuredCost(t *testing.T) {
	names := []string{"TestDedicated", "TestHeavyA", "TestHeavyB", "TestNew"}
	for _, cost := range []float64{0.01, 10000} {
		groups, err := partitionWorkflow(names, 3, 4, map[string]float64{
			"TestDedicated": cost, "TestHeavyA": 100, "TestHeavyB": 100,
		}, "TestDedicated")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(groups[0], []string{"TestDedicated"}) {
			t.Fatalf("dedicated fixture moved with timings: %v", groups)
		}
		var selected []string
		for _, group := range groups {
			if len(group) == 0 {
				t.Fatal("empty mandatory shard")
			}
			selected = append(selected, group...)
		}
		slices.Sort(selected)
		if !slices.Equal(selected, names) {
			t.Fatalf("coverage differs: %v", groups)
		}
	}
	for _, test := range []string{"TestMissing", "TestDedicated"} {
		shards := 3
		if test == "TestDedicated" {
			shards = 1
		}
		if _, err := partitionWorkflow(names, shards, 4, nil, test); err == nil {
			t.Fatal("accepted invalid dedicated partition", test, shards)
		}
	}
}

func TestTimingInventoryRejectsInvalidCosts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timings.json")
	for _, value := range []string{"-1", "0", "1e999", "true", `"1"`, "null", "NaN"} {
		if err := os.WriteFile(path, []byte(`{"packages":{"./pkg/prfix":{"TestA":`+value+`}}}`), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadDurations(path, prfixPackage); err == nil {
			t.Fatalf("accepted cost %s", value)
		}
	}
	for _, data := range []string{`{}`, `{"packages":null}`, `{"packages":{"./pkg/prfix":null}}`} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadDurations(path, prfixPackage); err == nil {
			t.Fatalf("accepted inventory %s", data)
		}
	}
}

func TestInvalidOptionsFailBeforeDiscovery(t *testing.T) {
	for _, args := range [][]string{
		{}, {"--all", "--shard", "0", "--shards", "4"}, {"--shard", "-1", "--shards", "4"},
		{"--shard", "4", "--shards", "4"}, {"--all", "--shards", "0"}, {"--all", "--shards", "4", "--package", "./other"},
		{"--shard", "0", "--shards", "4", "--report", "report.json", "--cache"},
		{"--all", "--shards", "4", "--report", "report.json"}, {"--shard", "0", "--shards", "4", "--list", "--report", "r"},
		{"--suite", "unknown"}, {"--suite", "all", "--shard", "0"}, {"--suite", "all", "--package", workflowPackage},
		{"--suite", "all", "--jobs", "0"}, {"--suite", "all", "--workflow-shards", "0"}, {"--suite", "all", "--prfix-shards", "0"}, {"--suite", "all", "--clirunner-shards", "0"},
		{"--suite", "all", "unexpected"},
	} {
		if _, err := parseOptions(args, io.Discard); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	for _, args := range [][]string{{"--all", "--shards", "4"}, {"--shard=0", "--shards=6"}, {"--suite", "all"}, {"--suite", "core"}, {"--suite", "support"}, {"--suite", "native"}, {"--package", clirunnerPackage, "--all", "--shards", "2"}} {
		if _, err := parseOptions(args, io.Discard); err != nil {
			t.Fatalf("rejected %v: %v", args, err)
		}
	}
}

func fixtureRunner(t *testing.T) *runner {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	data := `{"packages":{"./pkg/prfix":{"TestA":100,"TestB":100},"./pkg/workflows":{"TestA":100,"TestB":100},"./pkg/clirunner":{"TestA":100,"TestB":100}}}`
	if err := os.WriteFile(filepath.Join(root, "scripts", "race-test-durations.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "package-test-durations.json"), []byte(`{"packages":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	return &runner{root: root, stdout: io.Discard, stderr: io.Discard}
}

func TestSupportingPackagesStartLongestFirstWithoutChangingCoverage(t *testing.T) {
	r := fixtureRunner(t)
	data := `{"packages":{"example/a":1,"example/z":9,"example/stale":100}}`
	if err := os.WriteFile(filepath.Join(r.root, "scripts", "package-test-durations.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	r.execute = func(_ context.Context, args, env []string, out io.Writer) int {
		if slices.Equal(args, []string{"list", "./..."}) {
			fmt.Fprintln(out, "example/a\nexample/new\nexample/z")
		} else {
			t.Fatalf("unexpected execution: %v", args)
		}
		return 0
	}
	tasks, err := r.plan(t.Context(), options{suite: "native"})
	if err != nil {
		t.Fatal(err)
	}
	want := []task{{Package: "example/z"}, {Package: "example/a"}, {Package: "example/new"}}
	if !reflect.DeepEqual(tasks, want) {
		t.Fatalf("plan %v, want %v", tasks, want)
	}
}

func TestExecutionWrapperDoesNotWrapDiscoveryOrChangeSelection(t *testing.T) {
	r := fixtureRunner(t)
	var commands [][]string
	r.execute = func(_ context.Context, args, env []string, out io.Writer) int {
		commands = append(commands, slices.Clone(args))
		if slices.Contains(args, "-list") {
			fmt.Fprintln(out, "TestA\nTestB")
		}
		return 0
	}
	o, err := parseOptions([]string{"--package", workflowPackage, "--shard", "0", "--shards", "1", "--jobs", "1", "--exec", "fixture-wrapper argument"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if code := r.run(t.Context(), o); code != 0 {
		t.Fatal(code)
	}
	if len(commands) != 2 || slices.Contains(commands[0], "-exec") {
		t.Fatal("wrapper affected discovery", commands)
	}
	args := commands[1]
	index := slices.Index(args, "-exec")
	if index < 0 || args[index+1] != o.testExec || !slices.Contains(args, "-race") || !slices.Contains(args, "-count=1") {
		t.Fatal("execution lost wrapper, race checking or fresh results", args)
	}
	if args[slices.Index(args, "-run")+1] != "^(TestA|TestB)$" {
		t.Fatal("wrapper changed selected tests", args)
	}
}

func TestPackageTimingInventoryRejectsInvalidCosts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timings.json")
	for _, data := range []string{`{}`, `{"packages":null}`, `{"packages":{"a":0}}`, `{"packages":{"a":-1}}`, `{"packages":{"a":true}}`, `{"packages":{"a":1e999}}`} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadPackageDurations(path); err == nil {
			t.Fatalf("accepted inventory %s", data)
		}
	}
}

func TestDiscoveryWarmsRaceBuildAndExecutionPreservesEnvironment(t *testing.T) {
	t.Setenv("GORACE", "exitcode=42 halt_on_error=1")
	r := fixtureRunner(t)
	var mu sync.Mutex
	var executed []string
	r.execute = func(_ context.Context, args, env []string, out io.Writer) int {
		if slices.Contains(args, "-list") {
			if !slices.Contains(args, "-race") || !slices.Contains(env, "GORACE=exitcode=42 halt_on_error=1 atexit_sleep_ms=0") {
				t.Errorf("discovery: %v %v", args, env)
			}
			fmt.Fprint(out, "TestA\nTestB\nTestC\nTestD\n")
			return 0
		}
		if env != nil || !slices.Contains(args, "-race") || !slices.Contains(args, "-count=1") || !slices.Contains(args, workflowPackage) || !slices.Contains(args, "120m") {
			t.Errorf("execution: %v %v", args, env)
		}
		pattern := args[slices.Index(args, "-run")+1]
		mu.Lock()
		executed = append(executed, pattern)
		mu.Unlock()
		if regexp.MustCompile(pattern).MatchString("TestB") {
			return 7
		}
		return 0
	}
	o, _ := parseOptions([]string{"--package", workflowPackage, "--all", "--shards", "2"}, io.Discard)
	if code := r.run(t.Context(), o); code != 7 {
		t.Fatalf("status %d", code)
	}
	if len(executed) != 2 || os.Getenv("GORACE") != "exitcode=42 halt_on_error=1" {
		t.Fatal("execution coverage or environment changed")
	}
}

func TestCacheAndListNeverChangeCoverage(t *testing.T) {
	for _, list := range []bool{false, true} {
		r := fixtureRunner(t)
		var output bytes.Buffer
		r.stdout = &output
		executions := 0
		r.execute = func(_ context.Context, args, env []string, out io.Writer) int {
			if slices.Contains(args, "-list") {
				fmt.Fprint(out, "TestA\nTestB\n")
				return 0
			}
			executions++
			if slices.Contains(args, "-count=1") || !slices.Contains(args, "-race") {
				t.Errorf("cache changed command: %v", args)
			}
			if pattern := args[slices.Index(args, "-run")+1]; !regexp.MustCompile(pattern).MatchString("TestB") || regexp.MustCompile(pattern).MatchString("TestA") {
				t.Errorf("selection changed: %s", pattern)
			}
			return 0
		}
		o := options{pkg: prfixPackage, shard: 1, shards: 2, jobs: 1, cache: true, list: list}
		if code := r.run(t.Context(), o); code != 0 {
			t.Fatalf("status %d", code)
		}
		if list {
			var selected []task
			if err := json.Unmarshal(output.Bytes(), &selected); err != nil || len(selected) != 1 || !slices.Equal(selected[0].Tests, []string{"TestB"}) || executions != 0 {
				t.Fatalf("bad list: %s", output.String())
			}
		} else if executions != 1 {
			t.Fatalf("executions: %d", executions)
		}
	}
}

func TestReportsStreamAndAccountForEverySelectedTest(t *testing.T) {
	for _, tc := range []struct {
		name, events string
		exit, want   int
	}{
		{"success", "{\"Action\":\"output\",\"Output\":\"fixture output\\n\"}\n" + `{"Action":"pass","Test":"TestA/child","Elapsed":1}` + "\n" + `{"Action":"pass","Test":"TestA","Elapsed":2}` + "\n" + `{"Action":"skip","Test":"TestB","Elapsed":0}` + "\n", 0, 0},
		{"missing", `{"Action":"pass","Test":"TestA","Elapsed":2}` + "\n", 0, 1},
		{"failure", `{"Action":"fail","Test":"TestA","Elapsed":2}` + "\n", 9, 9},
		{"failed-success", `{"Action":"pass","Test":"TestA"}` + "\n" + `{"Action":"fail","Test":"TestB"}` + "\n", 0, 1},
		{"malformed", "invalid\n" + `{"Action":"pass","Test":"TestA"}` + "\n" + `{"Action":"pass","Test":"TestB"}` + "\n", 0, 1},
		{"extra", `{"Action":"pass","Test":"TestA"}` + "\n" + `{"Action":"pass","Test":"TestC"}` + "\n", 0, 1},
		{"duplicate", `{"Action":"pass","Test":"TestA"}` + "\n" + `{"Action":"pass","Test":"TestA"}` + "\n" + `{"Action":"pass","Test":"TestB"}` + "\n", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := fixtureRunner(t)
			var output bytes.Buffer
			r.stdout = &output
			r.execute = func(_ context.Context, args, env []string, out io.Writer) int {
				for _, flag := range []string{"-race", "-json", "-count=1", "120m", workflowPackage} {
					if !slices.Contains(args, flag) {
						t.Errorf("missing %s: %v", flag, args)
					}
				}
				fmt.Fprint(out, tc.events)
				return tc.exit
			}
			path := filepath.Join(t.TempDir(), "reports", "shard.json")
			if code := r.runTask(t.Context(), task{workflowPackage, []string{"TestA", "TestB"}}, false, path); code != tc.want {
				t.Fatalf("status %d, want %d", code, tc.want)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var report timingReport
			if err := json.Unmarshal(data, &report); err != nil {
				t.Fatal(err)
			}
			if report.Returncode != tc.want || report.Package != workflowPackage || !slices.Equal(report.Selected, []string{"TestA", "TestB"}) {
				t.Fatalf("bad report: %+v", report)
			}
			_, logged, ok := strings.Cut(output.String(), "RACE_TIMING_REPORT=")
			var copy timingReport
			if !ok || json.Unmarshal([]byte(logged), &copy) != nil || !reflect.DeepEqual(report, copy) {
				t.Fatalf("lost logged report: %s", output.String())
			}
			if tc.name == "success" && (!strings.HasPrefix(output.String(), "fixture output\n") || report.Results["TestA"].Elapsed != 2 || report.Results["TestB"].Action != "skip" || len(report.Results) != 2) {
				t.Fatalf("lost results: %+v", report)
			}
		})
	}
}

func TestShardBatchesRunConcurrentlyAndRetainOneCompleteReport(t *testing.T) {
	for _, tc := range []struct {
		pkg     string
		jobs    int
		failure bool
	}{{prfixPackage, 2, false}, {prfixPackage, 2, true}, {workflowPackage, 4, false}, {workflowPackage, 4, true}, {workflowPackage, 64, false}} {
		t.Run(fmt.Sprintf("%s/jobs=%d/failure=%v", tc.pkg, tc.jobs, tc.failure), func(t *testing.T) {
			r := fixtureRunner(t)
			var output bytes.Buffer
			r.stdout = &lockedWriter{writer: &output}
			selected := task{tc.pkg, []string{"TestA", "TestB", "TestNew"}}
			started := make(chan struct{}, 2)
			release := make(chan struct{})
			var mu sync.Mutex
			seen := map[string]int{}
			batches := 0
			r.execute = func(ctx context.Context, args, env []string, out io.Writer) int {
				mu.Lock()
				batches++
				mu.Unlock()
				if !slices.Contains(args, "-race") || !slices.Contains(args, "-count=1") || !slices.Contains(args, "-json") {
					t.Errorf("lost race checking, fresh execution or timing events: %v", args)
				}
				started <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
					return 1
				}
				pattern := regexp.MustCompile(args[slices.Index(args, "-run")+1])
				code := 0
				for _, name := range selected.Tests {
					if !pattern.MatchString(name) {
						continue
					}
					mu.Lock()
					seen[name]++
					mu.Unlock()
					action := "pass"
					if tc.failure && name == "TestB" {
						action, code = "fail", 7
					}
					fmt.Fprintf(out, "{\"Action\":%q,\"Test\":%q,\"Elapsed\":2}\n", action, name)
				}
				return code
			}
			path := filepath.Join(t.TempDir(), "shard.json")
			done := make(chan int, 1)
			go func() { done <- r.runShard(t.Context(), selected, tc.jobs, false, path) }()
			wantBatches := 2
			if tc.pkg == workflowPackage {
				wantBatches = 1
			}
			for range wantBatches {
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					close(release)
					t.Fatalf("selected shard did not start %d test processes", wantBatches)
				}
			}
			close(release)
			want := 0
			if tc.failure {
				want = 7
			}
			if code := <-done; code != want {
				t.Fatalf("status %d, want %d", code, want)
			}
			if batches != wantBatches {
				t.Fatalf("selected shard exceeded its fixture process budget: %d, want %d", batches, wantBatches)
			}
			for _, name := range selected.Tests {
				if seen[name] != 1 {
					t.Fatalf("test %s ran %d times", name, seen[name])
				}
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var report timingReport
			if err := json.Unmarshal(data, &report); err != nil {
				t.Fatal(err)
			}
			if report.Returncode != want || !slices.Equal(report.Selected, selected.Tests) || len(report.Results) != len(selected.Tests) {
				t.Fatalf("incomplete aggregate report: %+v", report)
			}
			if strings.Count(output.String(), "RACE_TIMING_REPORT=") != 1 {
				t.Fatalf("expected one shard report: %s", output.String())
			}
		})
	}
}

func TestWorkflowFixturesFinishBeforeParallelDecoderProcesses(t *testing.T) {
	for _, jobs := range []int{1, 4} {
		for _, failure := range []bool{false, true} {
			t.Run(fmt.Sprintf("jobs=%d/failure=%v", jobs, failure), func(t *testing.T) {
				r := fixtureRunner(t)
				var output bytes.Buffer
				r.stdout = &lockedWriter{writer: &output}
				selected := task{workflowPackage, []string{"TestFixture", "TestCheckpointDecoderDifferentialV1Repeated64Part0", "TestCheckpointDecoderDifferentialV1Repeated64Part1", "TestCheckpointDecoderDifferentialV1Repeated64Part2", "TestRunMarkerCarryCheckpoint10dd"}}
				started := make(chan struct{}, 4)
				release := make(chan struct{})
				var mu sync.Mutex
				exclusiveDone := false
				r.execute = func(ctx context.Context, args, env []string, out io.Writer) int {
					pattern := regexp.MustCompile(args[slices.Index(args, "-run")+1])
					if slices.Contains(args, "-race") != pattern.MatchString("TestFixture") {
						t.Error("fixture race coverage or serial codec mode changed", args)
					}
					if pattern.MatchString("TestFixture") {
						for _, name := range selected.Tests[1:] {
							if pattern.MatchString(name) {
								t.Error("deadline-bound fixture shares a decoder batch")
							}
						}
						mu.Lock()
						exclusiveDone = true
						mu.Unlock()
						action, code := "pass", 0
						if failure {
							action, code = "fail", 7
						}
						fmt.Fprintf(out, "{\"Action\":%q,\"Test\":\"TestFixture\",\"Elapsed\":1}\n", action)
						return code
					}
					mu.Lock()
					if !exclusiveDone {
						t.Error("decoder process overlaps the exclusive fixture phase")
					}
					mu.Unlock()
					started <- struct{}{}
					select {
					case <-release:
					case <-ctx.Done():
						return 1
					}
					for _, name := range selected.Tests[1:] {
						if pattern.MatchString(name) {
							fmt.Fprintf(out, "{\"Action\":\"pass\",\"Test\":%q,\"Elapsed\":1}\n", name)
						}
					}
					return 0
				}
				path := filepath.Join(t.TempDir(), "shard.json")
				done := make(chan int, 1)
				go func() { done <- r.runShard(t.Context(), selected, jobs, false, path) }()
				for range jobs {
					select {
					case <-started:
					case <-time.After(5 * time.Second):
						close(release)
						t.Fatal("decoder processes did not start concurrently after fixtures")
					}
				}
				close(release)
				want := 0
				if failure {
					want = 7
				}
				if code := <-done; code != want {
					t.Fatalf("status %d, want %d", code, want)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var report timingReport
				if err := json.Unmarshal(data, &report); err != nil {
					t.Fatal(err)
				}
				if report.Returncode != want || len(report.Results) != len(selected.Tests) {
					t.Fatalf("lost a phase's results or failure: %+v", report)
				}
				for _, name := range selected.Tests {
					mode := "unit"
					if name == "TestFixture" {
						mode = "race"
					}
					if report.Results[name].Mode != mode {
						t.Error("report lost actual instrumentation", name, report.Results[name])
					}
				}
			})
		}
	}
}

func TestUnknownMixedAndWholePackageSelectionsRetainRace(t *testing.T) {
	units := []string{"TestRunMarkerCarryCheckpoint10dd", "TestCheckpointDecoderDifferentialV1Small", "TestCheckpointDecoderDifferentialV2Small", "TestCheckpointDecoderDifferentialV2Repeated64", "TestCheckpointDecoderDifferentialV2Repeated64Output256KiB"}
	for i := range 8 {
		units = append(units, fmt.Sprintf("TestCheckpointDecoderDifferentialV1Repeated64Part%d", i), fmt.Sprintf("TestCheckpointDecoderDifferentialV1Repeated64Output256KiBPart%d", i))
	}
	r := fixtureRunner(t)
	r.testExec = "fixture-wrapper argument"
	for _, names := range [][]string{units, units[:1]} {
		args := r.testArgs(task{workflowPackage, names}, false)
		if slices.Contains(args, "-race") || !slices.Contains(args, "-race=false") || !slices.Contains(args, "-count=1") || !slices.Contains(args, r.testExec) || !slices.Contains(args, "120m") {
			t.Fatal("serial unit batch lost fresh execution, wrapper or deadline", args)
		}
	}
	for _, selected := range []task{
		{workflowPackage, nil},
		{workflowPackage, []string{"TestSnapshotDispatchOwnershipAndConcurrent"}},
		{workflowPackage, []string{"TestCheckpointDecoderDifferentialV1Small", "TestFixture"}},
		{workflowPackage, []string{"TestCheckpointDecoderDifferentialFuture"}},
		{workflowPackage, []string{"TestRunMarkerCarryCheckpoint10ddExtra"}},
		{workflowPackage, []string{"TestCheckpointDecoderDifferentialV1Repeated64Part8"}},
		{workflowPackage, []string{"TestCheckpointDecoderDifferentialV1SmallExtra"}},
		{prfixPackage, units[:1]},
	} {
		if args := r.testArgs(selected, false); !slices.Contains(args, "-race") {
			t.Fatal("selection unexpectedly lost race coverage", selected, args)
		}
	}
}

func TestSuiteAndAllEntrypointsSplitCodecUnitsWithinGlobalBudget(t *testing.T) {
	for _, entry := range [][]string{{"--suite", "core", "--workflow-shards", "2", "--clirunner-shards", "1"}, {"--package", workflowPackage, "--all", "--shards", "2"}} {
		t.Run(strings.Join(entry, " "), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := fixtureRunner(t)
				names := []string{"TestRunMarkerCarryCheckpoint10dd"}
				for i := range 8 {
					names = append(names, fmt.Sprintf("TestCheckpointDecoderDifferentialV1Repeated64Part%d", i))
				}
				var mu sync.Mutex
				active, maximum, fixtures, unitBatches := 0, 0, 0, 0
				seen := map[string]int{}
				release := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				r.execute = func(_ context.Context, args, env []string, out io.Writer) int {
					if slices.Equal(args, []string{"list", "./..."}) {
						fmt.Fprintln(out, "example/other\nexample/another")
						return 0
					}
					if slices.Contains(args, "-list") {
						fmt.Fprintln(out, "TestFixture\n"+strings.Join(names, "\n"))
						return 0
					}
					mu.Lock()
					active++
					maximum = max(maximum, active)
					mu.Unlock()
					defer func() { mu.Lock(); active--; mu.Unlock() }()
					if !slices.Contains(args, workflowPackage) {
						if !slices.Contains(args, "-race") {
							t.Error("supporting package lost race coverage", args)
						}
						return 0
					}
					pattern := regexp.MustCompile(args[slices.Index(args, "-run")+1])
					if pattern.MatchString("TestFixture") {
						if !slices.Contains(args, "-race") {
							t.Error("fixture lost race coverage", args)
						}
						for _, name := range names {
							if pattern.MatchString(name) {
								t.Error("mixed fixture and unit batch", args)
							}
						}
						mu.Lock()
						fixtures++
						mu.Unlock()
						return 0
					}
					if slices.Contains(args, "-race") {
						t.Error("serial unit phase kept race instrumentation", args)
					}
					mu.Lock()
					unitBatches++
					for _, name := range names {
						if pattern.MatchString(name) {
							seen[name]++
						}
					}
					mu.Unlock()
					<-release
					return 7
				}
				o, err := parseOptions(append(slices.Clone(entry), "--jobs", "2"), io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan int, 1)
				go func() { done <- r.run(t.Context(), o) }()
				synctest.Wait()
				if active != 2 || maximum != 2 || fixtures != 1 || unitBatches != 2 {
					t.Fatalf("active=%d maximum=%d fixture batches=%d unit batches=%d", active, maximum, fixtures, unitBatches)
				}
				for _, name := range names {
					if seen[name] != 1 {
						t.Errorf("test %s ran %d times", name, seen[name])
					}
				}
				unblock()
				if code := <-done; code != 7 {
					t.Fatal("unit failure lost", code)
				}
			})
		})
	}
}

func TestRepositorySuitesDiscoverPackagesAndIncludeExampleNormally(t *testing.T) {
	for _, suite := range []string{"support", "core", "all", "native"} {
		r := fixtureRunner(t)
		r.execute = func(_ context.Context, args, env []string, out io.Writer) int {
			if slices.Equal(args, []string{"list", "./..."}) {
				fmt.Fprint(out, "example/root\nexample/root/examples/pr-fix\nexample/root/pkg/prfix\nexample/root/pkg/workflows\nexample/root/pkg/clirunner\nexample/root/pkg/other\n")
			} else if slices.Contains(args, "-list") {
				fmt.Fprint(out, "TestA\nTestB\nTestC\nTestD\n")
			} else {
				t.Errorf("unexpected execution: %v", args)
			}
			return 0
		}
		o, _ := parseOptions([]string{"--suite", suite, "--workflow-shards", "2", "--prfix-shards", "3"}, io.Discard)
		tasks, err := r.plan(t.Context(), o)
		if err != nil {
			t.Fatal(err)
		}
		counts := map[string]int{}
		for _, task := range tasks {
			counts[task.Package]++
		}
		want := map[string]int{"example/root": 1, "example/root/examples/pr-fix": 1, "example/root/pkg/other": 1}
		if suite == "all" || suite == "core" {
			want[workflowPackage] = 2
		}
		if suite == "all" {
			want[prfixPackage] = 3
		}
		if suite != "native" {
			want[clirunnerPackage] = 2
		}
		if !reflect.DeepEqual(counts, want) {
			t.Fatalf("%s: %v, want %v", suite, counts, want)
		}
		if suite == "all" && (tasks[1].Package != clirunnerPackage || tasks[2].Package != workflowPackage || tasks[3].Package != prfixPackage) {
			t.Fatalf("suites do not overlap: %v", tasks)
		}
	}
}

func TestRealGoSubprocessDiscoveryExecutionAndReport(t *testing.T) {
	r := fixtureRunner(t)
	bin := t.TempDir()
	// A local executable exercises the actual pipe/Wait/error paths without
	// compiling nested test suites or requiring providers or Python.
	script := `#!/bin/sh
case "$*" in
  *-list*) printf 'TestA\nTestB\n' ;;
  *-json*) printf '%s\n' '{"Action":"pass","Test":"TestA","Elapsed":1}' ;;
  *) exit 7 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	r.execute = r.command
	groups, err := r.discover(t.Context(), prfixPackage, 2, 4, "")
	if err != nil || len(groups) != 2 {
		t.Fatalf("discovery: %v %v", groups, err)
	}
	if code := r.runTask(t.Context(), task{prfixPackage, groups[0]}, false, ""); code != 7 {
		t.Fatalf("lost subprocess failure: %d", code)
	}
	var output bytes.Buffer
	r.stdout = &output
	path := filepath.Join(t.TempDir(), "shard.json")
	if code := r.runTask(t.Context(), task{prfixPackage, groups[0]}, false, path); code != 0 {
		t.Fatalf("report status: %d", code)
	}
	if !strings.Contains(output.String(), "RACE_TIMING_REPORT=") {
		t.Fatal("missing report")
	}
	// A report-persistence error must fail and remain visible in the log.
	output.Reset()
	if code := r.runTask(t.Context(), task{prfixPackage, groups[0]}, false, filepath.Join(path, "invalid")); code == 0 || !strings.Contains(output.String(), `"returncode":1`) {
		t.Fatalf("report failure lost: %d %s", code, output.String())
	}
}

func TestFailedOrEmptyDiscoveryStartsNoTests(t *testing.T) {
	for _, code := range []int{0, 7} {
		for _, output := range []string{"", "example/root/pkg/prfix\nexample/root/pkg/workflows\n"} {
			r := fixtureRunner(t)
			calls := 0
			r.execute = func(_ context.Context, args, env []string, out io.Writer) int {
				calls++
				fmt.Fprint(out, output)
				return code
			}
			o, _ := parseOptions([]string{"--suite", "all"}, io.Discard)
			if status := r.run(t.Context(), o); status == 0 || calls != 1 {
				t.Fatalf("discovery did not fail closed: status=%d calls=%d", status, calls)
			}
		}
	}
	r := fixtureRunner(t)
	calls := 0
	r.execute = func(_ context.Context, args, env []string, out io.Writer) int {
		calls++
		fmt.Fprint(out, "TestA\n")
		return 0
	}
	o, _ := parseOptions([]string{"--all", "--shards", "2"}, io.Discard)
	if status := r.run(t.Context(), o); status == 0 || calls != 1 {
		t.Fatal("empty shard accepted")
	}
}

func TestWorkerLimitOverlapsTasksAndPreservesFailure(t *testing.T) {
	tasks := []task{{Package: "a"}, {Package: "b"}, {Package: "c"}, {Package: "d"}}
	started := make(chan string, len(tasks))
	release := make(chan struct{})
	done := make(chan int, 1)
	var mu sync.Mutex
	active, maximum, completed := 0, 0, 0
	go func() {
		done <- runTasks(t.Context(), tasks, 2, func(task task) int {
			mu.Lock()
			active++
			maximum = max(maximum, active)
			mu.Unlock()
			started <- task.Package
			<-release
			mu.Lock()
			active--
			completed++
			mu.Unlock()
			if task.Package == "b" {
				return 7
			}
			return 0
		})
	}()
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("tasks did not overlap")
		}
	}
	select {
	case name := <-started:
		t.Errorf("limit exceeded by %s", name)
	default:
	}
	close(release)
	select {
	case code := <-done:
		if code != 7 {
			t.Fatalf("lost failure: %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("tasks did not finish")
	}
	if maximum != 2 || completed != len(tasks) {
		t.Fatalf("maximum=%d completed=%d", maximum, completed)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if code := runTasks(ctx, tasks, 2, func(task) int { t.Error("started cancelled task"); return 0 }); code == 0 {
		t.Fatal("cancelled run succeeded")
	}
}

func TestMakeTestEntrypointsUseOnlyGo(t *testing.T) {
	// CI's recursive Make exports pipe descriptors that Go does not forward.
	// A fixture must not inherit that jobserver or its directory-printing flags.
	t.Setenv("MAKEFLAGS", "w -j2 --jobserver-auth=100,101")
	t.Setenv("MAKELEVEL", "2")
	root, err := repositoryRoot(mustWorkingDirectory(t))
	if err != nil {
		t.Fatal(err)
	}
	// make reads this in a subprocess; register it with Go's test cache too.
	if _, err := os.ReadFile(filepath.Join(root, "Makefile")); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"test", "test-core", "test-support", "test-native", "portable-prfix-test"} {
		t.Run(target, func(t *testing.T) {
			command := exec.CommandContext(t.Context(), "make", "--no-print-directory", "-n", "-f", filepath.Join(root, "Makefile"), target, "TEST_JOBS=2", "WORKFLOW_TEST_SHARDS=3", "PRFIX_TEST_SHARDS=5", "CLIRUNNER_TEST_SHARDS=7")
			command.Dir = t.TempDir()
			command.Env = makeFixtureEnvironment()
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, output)
			}
			text := strings.TrimSpace(string(output))
			if strings.Contains(text, "python") || strings.Count(text, "\n") != 0 {
				t.Fatalf("non-Go orchestration: %s", text)
			}
			if target == "portable-prfix-test" {
				if text != "go test ./examples/pr-fix" {
					t.Fatal(text)
				}
				return
			}
			suite := map[string]string{"test": "all", "test-core": "core", "test-support": "support", "test-native": "native"}[target]
			if !strings.HasPrefix(text, "go run ./cmd/test-runner --suite "+suite+" --jobs 2") {
				t.Fatal(text)
			}
			if (target == "test" || target == "test-core") && (!strings.Contains(text, "--workflow-shards 3") || !strings.Contains(text, "--cache")) {
				t.Fatal(text)
			}
			if target != "test-native" && !strings.Contains(text, "--clirunner-shards 7") {
				t.Fatal("CLI runner shard override was not forwarded", text)
			}
			if target == "test" && !strings.Contains(text, "--prfix-shards 5") {
				t.Fatal(text)
			}
		})
	}
}

func makeFixtureEnvironment() []string {
	var environment []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "MAKEFLAGS", "MFLAGS", "MAKELEVEL", "MAKEOVERRIDES", "GNUMAKEFLAGS":
			continue
		}
		environment = append(environment, entry)
	}
	return environment
}

func mustWorkingDirectory(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

type ciStep struct {
	Run  string            `yaml:"run"`
	Uses string            `yaml:"uses"`
	With map[string]string `yaml:"with"`
	Env  map[string]string `yaml:"env"`
}

// Follow local composite actions so the coverage guard checks the commands
// executed by each job, including the package and shard input bindings.
func ciCommands(t *testing.T, root string, steps []ciStep, inputs map[string]string, depth int) string {
	t.Helper()
	if depth > 8 {
		t.Fatal("local CI action recursion")
	}
	resolve := func(value string) string {
		for key, input := range inputs {
			value = strings.ReplaceAll(value, "${{ inputs."+key+" }}", input)
		}
		return value
	}
	var commands strings.Builder
	for _, step := range steps {
		if strings.HasPrefix(step.Uses, "./.github/actions/") {
			data, err := os.ReadFile(filepath.Join(root, step.Uses, "action.yml"))
			if err != nil {
				t.Fatal(err)
			}
			var action struct {
				Inputs map[string]struct{ Default string } `yaml:"inputs"`
				Runs   struct {
					Using string   `yaml:"using"`
					Steps []ciStep `yaml:"steps"`
				} `yaml:"runs"`
			}
			if err := yaml.Unmarshal(data, &action); err != nil {
				t.Fatal(err)
			}
			if action.Runs.Using != "composite" {
				t.Fatal("local CI coverage action must be composite", step.Uses)
			}
			bound := map[string]string{}
			for key, input := range action.Inputs {
				bound[key] = input.Default
			}
			for key, value := range step.With {
				bound[key] = resolve(value)
			}
			commands.WriteString(ciCommands(t, root, action.Runs.Steps, bound, depth+1))
			continue
		}
		run := regexp.MustCompile(`\$([A-Z_][A-Z0-9_]*)`).ReplaceAllStringFunc(step.Run, func(variable string) string {
			if value, ok := step.Env[variable[1:]]; ok {
				return value
			}
			return variable
		})
		commands.WriteString(strings.ReplaceAll(resolve(run), `"`, "") + "\n")
	}
	return commands.String()
}

func TestCIKeepsRaceShardsMandatory(t *testing.T) {
	root, err := repositoryRoot(mustWorkingDirectory(t))
	if err != nil {
		t.Fatal(err)
	}
	type job struct {
		Needs    []string `yaml:"needs"`
		Steps    []ciStep `yaml:"steps"`
		Strategy struct {
			Matrix struct {
				Shards    []int    `yaml:"shard"`
				Platforms []string `yaml:"platform"`
				Include   []struct {
					Platform string `yaml:"platform"`
				} `yaml:"include"`
			} `yaml:"matrix"`
		} `yaml:"strategy"`
	}
	for _, name := range []string{"test.yml"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(root, ".github/workflows", name))
			if err != nil {
				t.Fatal(err)
			}
			var workflow struct {
				Jobs map[string]job `yaml:"jobs"`
			}
			if err := yaml.Unmarshal(data, &workflow); err != nil {
				t.Fatal(err)
			}
			key := "clirunner-race"
			if name == "pre-release.yml" {
				key = "native-clirunner-race"
			}
			selected, ok := workflow.Jobs[key]
			if !ok || !slices.Contains(workflow.Jobs["required"].Needs, key) {
				t.Fatal("CLI runner coverage is not mandatory", key)
			}
			if !slices.Equal(selected.Strategy.Matrix.Shards, []int{0}) {
				t.Fatal("incomplete CLI runner partition")
			}
			runs := ciCommands(t, root, selected.Steps, nil, 0)
			if !strings.Contains(runs, "--package ./pkg/clirunner") || !strings.Contains(runs, "--shard ${{ matrix.shard }} --shards 1") || !strings.Contains(runs, "--report") {
				t.Fatal("CLI runner partition or fresh report omitted", runs)
			}
			native := ciCommands(t, root, workflow.Jobs["native"].Steps, nil, 0)
			if !strings.Contains(native, "make ci-native-check") {
				t.Fatal("native coverage does not match the standalone race jobs", native)
			}
			critical, exists := workflow.Jobs["workflows-critical-race"]
			remaining := workflow.Jobs["workflows-race"]
			if !exists || !slices.Contains(workflow.Jobs["required"].Needs, "workflows-critical-race") || !slices.Contains(workflow.Jobs["required"].Needs, "workflows-race") {
				t.Fatal("critical or remaining workflow coverage is not mandatory")
			}
			partition := append([]int{0}, remaining.Strategy.Matrix.Shards...)
			slices.Sort(partition)
			if !slices.Equal(partition, []int{0, 1, 2, 3, 4, 5, 6, 7}) {
				t.Fatal("workflow partition has missing or duplicate shards", partition)
			}
			for _, check := range []struct {
				job   job
				shard string
			}{{critical, "0"}, {remaining, "${{ matrix.shard }}"}} {
				runs := ciCommands(t, root, check.job.Steps, nil, 0)
				if !strings.Contains(runs, "--package ./pkg/workflows") || !strings.Contains(runs, "--shard "+check.shard+" --shards 8") || !strings.Contains(runs, "--report") {
					t.Fatal("workflow partition execution or evidence omitted", runs)
				}
				for _, step := range check.job.Steps {
					if step.Uses == "./.github/actions/race-shard" && step.With["dedicated-test"] != "TestPortablePRFixAuthoredDefaults" {
						t.Fatal("inconsistent dedicated workflow fixture", step.With)
					}
				}
			}
			if name == "pre-release.yml" {
				var platforms []string
				for _, row := range workflow.Jobs["native"].Strategy.Matrix.Include {
					platforms = append(platforms, row.Platform)
				}
				actual := slices.Clone(selected.Strategy.Matrix.Platforms)
				slices.Sort(platforms)
				slices.Sort(actual)
				if len(platforms) == 0 || !slices.Equal(platforms, actual) {
					t.Fatal("CLI runner shards omit a native release platform", actual, platforms)
				}
			}
		})
	}
}

func TestNativeCheckStagesOverlapAndPropagateFailure(t *testing.T) {
	t.Setenv("MAKEFLAGS", "w -j2 --jobserver-auth=100,101")
	t.Setenv("MAKELEVEL", "2")
	root, err := repositoryRoot(mustWorkingDirectory(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			dir := t.TempDir()
			makefile := "include " + filepath.Join(root, "Makefile") + `
release-tooling-test portable-prfix-test:
	@:
go-locks-check:
	@touch admitted
test-native check-tools build:
	@./stage.sh $@
`
			script := `#!/bin/sh
set -eu
STAGE=$1
test -f admitted
touch "started-$STAGE"
mkdir "active-$STAGE"
trap 'rmdir "active-$STAGE"' EXIT
set -- active-*
test "$#" -le 2
remaining=200
while :; do
  set -- started-*
  test "$#" -ge 2 && break
  remaining=$((remaining - 1))
  test "$remaining" -gt 0 || exit 8
  sleep 0.01
done
sleep 0.05
test "${FAIL_STAGE:-}" != "$STAGE" || exit 7
`
			if err := os.WriteFile(filepath.Join(dir, "Makefile"), []byte(makefile), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "stage.sh"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "make", "ci-native-check", "CI_CHECK_JOBS=2")
			cmd.Dir = dir
			cmd.Env = append(makeFixtureEnvironment(), "FAIL_STAGE=")
			if fail {
				cmd.Env = append(os.Environ(), "FAIL_STAGE=check-tools")
			}
			output, err := cmd.CombinedOutput()
			if (err != nil) != fail {
				t.Fatalf("failure=%v, error=%v: %s", fail, err, output)
			}
			for _, name := range []string{"test-native", "check-tools", "build"} {
				if _, err := os.Stat(filepath.Join(dir, "started-"+name)); err != nil {
					t.Fatalf("stage %s was omitted: %v\n%s", name, err, output)
				}
			}
		})
	}
}

func TestPRFixRecoveryFixturesUseTwoParallelProcesses(t *testing.T) {
	r := fixtureRunner(t)
	r.execute = func(_ context.Context, args, _ []string, _ io.Writer) int {
		if !slices.Contains(args, "-parallel=2") || !slices.Contains(args, "-race") || !slices.Contains(args, "-count=1") {
			t.Fatalf("unbounded or uninstrumented fixture execution: %v", args)
		}
		return 0
	}
	if code := r.runTask(t.Context(), task{Package: prfixPackage}, false, ""); code != 0 {
		t.Fatal(code)
	}
}

func TestChecksHaveOneExampleHelperOwner(t *testing.T) {
	root, err := repositoryRoot(mustWorkingDirectory(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(filepath.Join(root, "Makefile")); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"check", "ci-native-check"} {
		t.Run(target, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "make", "--no-print-directory", "-n", "-f", filepath.Join(root, "Makefile"), target)
			cmd.Dir = root
			cmd.Env = makeFixtureEnvironment()
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, output)
			}
			text := string(output)
			helpers := strings.Count(text, "go test ./examples/pr-fix")
			if target == "check" && helpers != 1 {
				t.Fatalf("standalone helper coverage: %s", text)
			}
			if target == "ci-native-check" && (helpers != 0 || strings.Count(text, "go run ./cmd/test-runner --suite native ") != 1) {
				t.Fatalf("CI must own helpers through exactly one native suite: %s", text)
			}
		})
	}
}

func TestPreReleaseRacePoolKeepsEverySuitePlatformAndShard(t *testing.T) {
	root, err := repositoryRoot(mustWorkingDirectory(t))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, ".github/workflows/pre-release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		Suite, Platform, Runner string
		Shard, Shards           int
	}
	type job struct {
		Needs    []string
		Steps    []ciStep
		Strategy struct {
			MaxParallel string `yaml:"max-parallel"`
			Matrix      struct{ Include []row }
		}
	}
	var workflow struct{ Jobs map[string]job }
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	pool, ok := workflow.Jobs["native-race"]
	if !ok || !slices.Contains(workflow.Jobs["required"].Needs, "native-race") {
		t.Fatal("shared race pool is not required")
	}
	if pool.Strategy.MaxParallel != "${{ github.event_name == 'workflow_dispatch' && fromJSON(inputs.matrix_parallelism) || 256 }}" {
		t.Fatal("manual capacity or tag capacity changed", pool.Strategy.MaxParallel)
	}
	expected := map[string]bool{}
	runners := map[string]string{}
	for _, native := range workflow.Jobs["native"].Strategy.Matrix.Include {
		runners[native.Platform] = native.Runner
		for suite, count := range map[string]int{"prfix": 6, "workflows": 4, "clirunner": 2} {
			for shard := range count {
				expected[fmt.Sprintf("%s/%s/%d/%d", native.Platform, suite, shard, count)] = true
			}
		}
	}
	if len(expected) != 24 {
		t.Fatal("native platforms changed", runners)
	}
	for _, selected := range pool.Strategy.Matrix.Include {
		key := fmt.Sprintf("%s/%s/%d/%d", selected.Platform, selected.Suite, selected.Shard, selected.Shards)
		if !expected[key] || selected.Runner != runners[selected.Platform] {
			t.Fatal("unexpected, duplicated or wrongly hosted shard", selected)
		}
		delete(expected, key)
	}
	if len(expected) != 0 {
		t.Fatal("missing race shards", expected)
	}
	var action *ciStep
	for i := range pool.Steps {
		if pool.Steps[i].Uses == "./.github/actions/race-shard" {
			action = &pool.Steps[i]
		}
	}
	if action == nil {
		t.Fatal("race pool does not execute the shared race action")
	}
	for _, name := range []string{"suite", "shard", "shards", "platform"} {
		if action.With[name] != "${{ matrix."+name+" }}" {
			t.Fatal("race selection is not forwarded", name, action.With)
		}
	}
}
