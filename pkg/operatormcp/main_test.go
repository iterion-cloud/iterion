package operatormcp

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/pricingtest"
	"github.com/iterion-cloud/iterion/pkg/cli"
)

// The test binary links a live model-pricing tier: isolate it from the
// host's cache and the network (#3257). A copy of this binary that local_run
// spawned as its runner (useTestBinaryAsRunner) acts as that runner instead
// of running the tests (runnerChild), isolated the same way.
func TestMain(m *testing.M) {
	if mode := os.Getenv(runnerChildEnv); mode != "" {
		os.Exit(pricingtest.Run(func() int { return runnerChild(mode, os.Args[1:]) }))
	}
	os.Exit(pricingtest.Run(m.Run))
}

// runnerChildEnv names the runner child mode of this test binary: set in the
// environment of a test that makes the binary the iterion local_run spawns,
// the spawned copy inherits it and acts as the runner.
const runnerChildEnv = "OPERATORMCP_TEST_RUNNER_CHILD"

// The runner child modes.
const (
	// runnerChildIterion acts as `iterion`: the argv buildRunnerArgs gives is
	// mapped to the cli.RunOptions `iterion run` builds from it
	// (runnerChildOptions), and cli.RunRun runs them.
	runnerChildIterion = "iterion"
	// runnerChildBoom writes "boom" to its stderr and exits 3: a runner that
	// ends before any birth.
	runnerChildBoom = "boom"
	// runnerChildBlock births nothing and waits until the file
	// runnerChildReleaseEnv names exists, then exits 0: a runner still
	// starting.
	runnerChildBlock = "block"
)

// runnerChildExactEnv, set to runnerChildExactApplied, makes an iterion child
// take the exact-births grant and read every store's exact-births ledger
// applied before it runs (runnerChildExactBirths), as an iterion_exact test
// does in its own process.
const (
	runnerChildExactEnv     = "OPERATORMCP_TEST_RUNNER_CHILD_EXACT"
	runnerChildExactApplied = "applied"
)

// runnerChildReleaseEnv names the file a blocked child waits for.
const runnerChildReleaseEnv = "OPERATORMCP_TEST_RUNNER_CHILD_RELEASE"

// runnerChildBlockBound ends a blocked child its test never released.
const runnerChildBlockBound = 2 * time.Minute

// runnerChildExactBirths takes the exact-births grant and reads every
// store's exact-births ledger applied, for the rest of the child's life. The
// iterion_exact build's tests set it (tools_local_launch_exact_test.go); it
// is nil in a build without the tag, which has no grant to take.
var runnerChildExactBirths func() error

// runnerChild runs this binary as local_run's runner, in mode, on the argv
// the runner was spawned with, and returns its exit status.
func runnerChild(mode string, argv []string) int {
	switch mode {
	case runnerChildBoom:
		fmt.Fprint(os.Stderr, "boom")
		return 3
	case runnerChildBlock:
		return blockRunnerChild(os.Getenv(runnerChildReleaseEnv))
	case runnerChildIterion:
		return iterionRunnerChild(argv)
	default:
		fmt.Fprintf(os.Stderr, "operatormcp test runner child: unknown mode %q\n", mode)
		return 2
	}
}

// iterionRunnerChild runs argv as `iterion` runs it.
func iterionRunnerChild(argv []string) int {
	switch exact := os.Getenv(runnerChildExactEnv); {
	case exact == "":
	case exact != runnerChildExactApplied:
		fmt.Fprintf(os.Stderr, "operatormcp test runner child: %s=%q, want %q\n", runnerChildExactEnv, exact, runnerChildExactApplied)
		return 2
	case runnerChildExactBirths == nil:
		fmt.Fprintf(os.Stderr, "operatormcp test runner child: %s is set, and this test binary was built without the iterion_exact tag\n", runnerChildExactEnv)
		return 2
	default:
		if err := runnerChildExactBirths(); err != nil {
			fmt.Fprintf(os.Stderr, "operatormcp test runner child: exact births: %v\n", err)
			return 2
		}
	}
	opts, err := runnerChildOptions(argv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "operatormcp test runner child: %v\n", err)
		return 2
	}
	if err := cli.RunRun(context.Background(), opts, &cli.Printer{W: os.Stdout, Format: cli.OutputHuman}); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	return 0
}

// blockRunnerChild waits until release exists, within runnerChildBlockBound.
func blockRunnerChild(release string) int {
	if release == "" {
		fmt.Fprintf(os.Stderr, "operatormcp test runner child: %s is unset\n", runnerChildReleaseEnv)
		return 2
	}
	for deadline := time.Now().Add(runnerChildBlockBound); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(release); err == nil {
			return 0
		}
	}
	fmt.Fprintf(os.Stderr, "operatormcp test runner child: %s did not appear within %s\n", release, runnerChildBlockBound)
	return 4
}

// runnerChildOptions maps the argv buildRunnerArgs gives a local_run runner
// to the cli.RunOptions `iterion run` builds from it (cmd/iterion/run.go):
// its positional file, each flag buildRunnerArgs emits to its field, and the
// CLI's defaults for the flags it does not (--auto-merge's true). A flag
// buildRunnerArgs does not emit is refused, so an argv that grows a flag
// this map does not read fails the tests that spawn it. The map is test-side:
// the real binary's is the cobra command, which e2e's
// TestMCPServer_DetachedRunSurvivesServerExit drives.
func runnerChildOptions(argv []string) (cli.RunOptions, error) {
	if len(argv) < 2 || argv[0] != "run" {
		return cli.RunOptions{}, fmt.Errorf("argv %q is not `run <file> ...`", argv)
	}
	opts := cli.RunOptions{File: argv[1], AutoMerge: true}
	var vars []string
	for i := 2; i < len(argv); i++ {
		name := argv[i]
		switch name {
		case "--background":
			opts.Background = true
			continue
		case "--no-interactive":
			opts.NoInteractive = true
			continue
		}
		if i+1 >= len(argv) {
			return cli.RunOptions{}, fmt.Errorf("flag %s has no value in argv %q", name, argv)
		}
		i++
		value := argv[i]
		var err error
		switch name {
		case "--run-id":
			opts.RunID = value
		case "--var":
			vars = append(vars, value)
		case "--timeout":
			opts.Timeout, err = time.ParseDuration(value)
		case "--merge-into":
			opts.MergeInto = value
		case "--branch-name":
			opts.BranchName = value
		case "--max-cost-usd":
			opts.Budget.MaxCostUSD, err = strconv.ParseFloat(value, 64)
		case "--max-tokens":
			opts.Budget.MaxTokens, err = strconv.Atoi(value)
		case "--max-duration":
			opts.Budget.MaxDuration = value
		case "--max-iterations":
			opts.Budget.MaxIterations, err = strconv.Atoi(value)
		case "--max-parallel-branches":
			opts.Budget.MaxParallelBranches, err = strconv.Atoi(value)
		case "--store-dir":
			opts.StoreDir = value
		default:
			return cli.RunOptions{}, fmt.Errorf("flag %s is not one buildRunnerArgs emits for run", name)
		}
		if err != nil {
			return cli.RunOptions{}, fmt.Errorf("flag %s=%q: %w", name, value, err)
		}
	}
	if len(vars) > 0 {
		parsed, err := cli.ParseVarFlags(vars)
		if err != nil {
			return cli.RunOptions{}, err
		}
		opts.Vars = parsed
	}
	return opts, nil
}
