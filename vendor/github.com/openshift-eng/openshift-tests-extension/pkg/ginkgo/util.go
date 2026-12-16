package ginkgo

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	"github.com/onsi/gomega"

	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"

	ext "github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
)

func configureGinkgo() (*types.SuiteConfig, *types.ReporterConfig, error) {
	if !ginkgo.GetSuite().InPhaseBuildTree() {
		if err := ginkgo.GetSuite().BuildTree(); err != nil {
			return nil, nil, fmt.Errorf("couldn't build ginkgo tree: %w", err)
		}
	}

	// Ginkgo initialization
	ginkgo.GetSuite().ClearBeforeAndAfterSuiteNodes()
	suiteConfig, reporterConfig := ginkgo.GinkgoConfiguration()
	suiteConfig.RandomizeAllSpecs = true
	suiteConfig.Timeout = 24 * time.Hour
	reporterConfig.NoColor = true
	reporterConfig.Verbose = true
	ginkgo.SetReporterConfig(reporterConfig)

	// Write output to Stderr
	ginkgo.GinkgoWriter = ginkgo.NewWriter(os.Stderr)
	ginkgo.GinkgoLogr = GinkgoLogrFunc(ginkgo.GinkgoWriter)

	gomega.RegisterFailHandler(ginkgo.Fail)

	return &suiteConfig, &reporterConfig, nil
}

// BuildExtensionTestSpecsFromOpenShiftGinkgoSuite generates OTE specs for Gingko tests. While OTE isn't limited to
// calling ginkgo tests, anything that implements the ExtensionTestSpec interface can be used, it's the most common
// course of action.  The typical use case is to omit selectFns, but if provided, these will filter the returned list
// of specs, applied in the order provided.
func BuildExtensionTestSpecsFromOpenShiftGinkgoSuite(selectFns ...ext.SelectFunction) (ext.ExtensionTestSpecs, error) {
	var specs ext.ExtensionTestSpecs
	var enforceSerialExecutionForGinkgo sync.Mutex // in-process parallelization for ginkgo is impossible so far

	if _, _, err := configureGinkgo(); err != nil {
		return nil, err
	}

	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("couldn't get current working directory: %w", err)
	}

	ginkgo.GetSuite().WalkTests(func(name string, spec types.TestSpec) {
		var codeLocations []string
		for _, cl := range spec.CodeLocations() {
			codeLocations = append(codeLocations, cl.String())
		}

		testCase := &ext.ExtensionTestSpec{
			Name:          spec.Text(),
			Labels:        sets.New[string](spec.Labels()...),
			CodeLocations: codeLocations,
			Lifecycle:     GetLifecycle(spec.Labels()),
			Run: func(ctx context.Context) *ext.ExtensionTestResult {
				enforceSerialExecutionForGinkgo.Lock()
				defer enforceSerialExecutionForGinkgo.Unlock()

				suiteConfig, reporterConfig, _ := configureGinkgo()

				result := &ext.ExtensionTestResult{
					Name: spec.Text(),
				}

				ginkgo.GetSuite().RunSpec(spec, ginkgo.Labels{}, "", cwd, ginkgo.GetFailer(), ginkgo.GetWriter(), *suiteConfig,
					*reporterConfig)
				summary := findSpecReport(ginkgo.GetSuite().GetReport().SpecReports)

				result.Output = summary.CapturedGinkgoWriterOutput
				result.Error = summary.CapturedStdOutErr

				switch summary.State {
				case types.SpecStatePassed:
					result.Result = ext.ResultPassed
				case types.SpecStateSkipped, types.SpecStatePending:
					result.Result = ext.ResultSkipped
					if len(summary.Failure.Message) > 0 {
						result.Output = fmt.Sprintf(
							"%s\n skip [%s:%d]: %s\n",
							result.Output,
							lastFilenameSegment(summary.Failure.Location.FileName),
							summary.Failure.Location.LineNumber,
							summary.Failure.Message,
						)
					} else if len(summary.Failure.ForwardedPanic) > 0 {
						result.Output = fmt.Sprintf(
							"%s\n skip [%s:%d]: %s\n",
							result.Output,
							lastFilenameSegment(summary.Failure.Location.FileName),
							summary.Failure.Location.LineNumber,
							summary.Failure.ForwardedPanic,
						)
					}
				case types.SpecStateFailed, types.SpecStatePanicked, types.SpecStateInterrupted, types.SpecStateAborted:
					result.Result = ext.ResultFailed
					var errors []string
					if len(summary.Failure.ForwardedPanic) > 0 {
						if len(summary.Failure.Location.FullStackTrace) > 0 {
							errors = append(errors, fmt.Sprintf("\n%s\n", summary.Failure.Location.FullStackTrace))
						}
						errors = append(errors, fmt.Sprintf("fail [%s:%d]: Test Panicked: %s", lastFilenameSegment(summary.Failure.Location.FileName), summary.Failure.Location.LineNumber, summary.Failure.ForwardedPanic))
					}
					errors = append(errors, fmt.Sprintf("fail [%s:%d]: %s", lastFilenameSegment(summary.Failure.Location.FileName), summary.Failure.Location.LineNumber, summary.Failure.Message))
					result.Error = strings.Join(errors, "\n")
				case types.SpecStateTimedout:
					result.Result = ext.ResultFailed
					var errors []string
					for _, additionalFailure := range summary.AdditionalFailures {
						collectAdditionalFailures(&errors, "  ", additionalFailure.Failure)
					}
					if summary.Failure.AdditionalFailure != nil {
						collectAdditionalFailures(&errors, "  ", summary.Failure.AdditionalFailure.Failure)
					}
					errors = append(errors, fmt.Sprintf("fail [%s:%d]: %s", lastFilenameSegment(summary.Failure.Location.FileName), summary.Failure.Location.LineNumber, summary.Failure.Message))
					result.Error = strings.Join(errors, "\n")
				case types.SpecStateInvalid:
					result.Result = ext.ResultFailed
					result.Error = fmt.Sprintf("test produced no spec report; this is a bug in the test framework: %#v", summary)
				default:
					result.Result = ext.ResultFailed
					result.Error = fmt.Sprintf("test produced unknown outcome: %#v", summary)
				}

				return result
			},
		}
		testCase.RunParallel = runParallelWithSpecEnv(testCase, name)
		specs = append(specs, testCase)
	})

	// Default select function is to exclude vendored specs.  When relying on Kubernetes test framework for its helpers,
	// it also unfortunately ends up importing *all* Gingko specs.  This is unsafe: it would potentially override the
	// kube specs already present in origin.  The best course of action is enforce this behavior on everyone.  If for
	// some reason, you must include vendored specs, you can opt-in directly by supplying your own SelectFunctions or using
	// AllTestsIncludedVendored().
	if len(selectFns) == 0 {
		selectFns = []ext.SelectFunction{ext.ModuleTestsOnly()}
	}

	for _, selectFn := range selectFns {
		specs = specs.Select(selectFn)
	}

	return specs, nil
}

func Informing() ginkgo.Labels {
	return ginkgo.Label(fmt.Sprintf("Lifecycle:%s", ext.LifecycleInforming))
}

func Slow() ginkgo.Labels {
	return ginkgo.Label("SLOW")
}

func Blocking() ginkgo.Labels {
	return ginkgo.Label(fmt.Sprintf("Lifecycle:%s", ext.LifecycleBlocking))
}

// Suites declares that a test belongs to the named suites. Each name
// becomes a ginkgo label whose encoding is an implementation detail of
// this package; static suite qualifiers select on it via SuiteQualifier,
// so callers and qualifier authors never handle the encoding directly.
// Labels are not part of the test name, so changing a test's suites
// never affects its result history.
//
// Suite names must consist of letters, digits, '-', '_' and '/'.
// Suites panics on any other name so the error surfaces at the call
// site instead of at spec registration or as a silently unsatisfiable
// qualifier, mirroring MustLifecycle.
func Suites(names ...string) ginkgo.Labels {
	labels := make([]string, 0, len(names))
	for _, name := range names {
		labels = append(labels, suiteLabel(name))
	}
	return ginkgo.Label(labels...)
}

// SuiteQualifier returns a CEL qualifier expression that selects tests
// declaring membership in the named suite, for a suite's Qualifiers:
//
//	Qualifiers: []string{SuiteQualifier("openshift/conformance/parallel/stable-05")}
//
// The expression is written against the top-level "labels" variable,
// which the extension CEL environment declares as a list of strings.
func SuiteQualifier(name string) string {
	return fmt.Sprintf(`labels.exists(l, l==%q)`, suiteLabel(name))
}

// GetSuites returns the suite names carried by the given labels: every
// label that Suites would produce for some valid suite name, decoded
// back to that name. Any other label — a different prefix (including a
// differently cased one), or a value that is not exactly the encoding
// of a valid name — is ignored, since no qualifier selects it.
func GetSuites(labels ginkgo.Labels) []string {
	var suites []string
	for _, label := range labels {
		res := strings.SplitN(label, ":", 2)
		if len(res) != 2 || res[0] != "suite" {
			continue
		}
		name := suiteName(res[1])
		if !suiteNameRe.MatchString(name) || encodeSuiteName(name) != res[1] {
			continue
		}
		suites = append(suites, name)
	}
	return suites
}

// suiteNameRe bounds suite names to the characters that are safe in both
// a ginkgo label value and a CEL string literal: letters, digits, '-',
// '_' and '/' (which suiteLabel encodes as '.'). In particular this
// excludes quotes and backslashes, which would break the CEL expression
// SuiteQualifier builds, and whitespace, which ginkgo trims from labels
// at registration — a trailing space would otherwise make a test's label
// and its suite's qualifier silently disagree.
var suiteNameRe = regexp.MustCompile(`^[a-zA-Z0-9/_-]+$`)

// suiteLabel returns the ginkgo label that represents membership in the
// named suite: "suite:" followed by the name with '/' encoded as '.',
// since ginkgo's ValidateAndCleanupLabel rejects '/' among "&|!,()/".
// Names are bounded by suiteNameRe; '.' is rejected with a dedicated
// message because it is reserved as the encoding of '/' and a
// pre-existing '.' would not round-trip.
func suiteLabel(name string) string {
	if !suiteNameRe.MatchString(name) {
		if strings.Contains(name, ".") {
			panic(fmt.Sprintf("invalid suite name %q: must not contain '.', which is reserved as the label encoding of '/'", name))
		}
		panic(fmt.Sprintf("invalid suite name: %q (must match %s)", name, suiteNameRe))
	}
	return "suite:" + encodeSuiteName(name)
}

// encodeSuiteName encodes a suite name as a label value.
func encodeSuiteName(name string) string {
	return strings.ReplaceAll(name, "/", ".")
}

// suiteName decodes a suite label value back to its suite name.
func suiteName(value string) string {
	return strings.ReplaceAll(value, ".", "/")
}

func GetLifecycle(labels ginkgo.Labels) ext.Lifecycle {
	for _, label := range labels {
		res := strings.Split(label, ":")
		if len(res) != 2 || !strings.EqualFold(res[0], "lifecycle") {
			continue
		}
		return MustLifecycle(res[1]) // this panics if unsupported lifecycle is used
	}

	return ext.LifecycleBlocking
}

func MustLifecycle(l string) ext.Lifecycle {
	switch ext.Lifecycle(l) {
	case ext.LifecycleInforming, ext.LifecycleBlocking:
		return ext.Lifecycle(l)
	default:
		panic(fmt.Sprintf("unknown test lifecycle: %s", l))
	}
}

// runParallelWithSpecEnv returns a RunParallel func that reads the spec's Env and
// Timeout at invocation time, so BeforeSpawn mutations are visible to the child.
func runParallelWithSpecEnv(testCase *ext.ExtensionTestSpec, name string) func(ctx context.Context) *ext.ExtensionTestResult {
	// Reads testCase.Env at call time so BeforeSpawn mutations are visible.
	// NewScheduler rejects duplicate spec pointers, so this spec has one execution.
	return func(ctx context.Context) *ext.ExtensionTestResult {
		timeout := 90 * time.Minute
		if testCase.Timeout > 0 {
			timeout = testCase.Timeout
		}
		return SpawnProcessToRunTestWithEnv(ctx, name, timeout, testCase.Env)
	}
}

func lastFilenameSegment(filename string) string {
	if parts := strings.Split(filename, "/vendor/"); len(parts) > 1 {
		return parts[len(parts)-1]
	}
	if parts := strings.Split(filename, "/src/"); len(parts) > 1 {
		return parts[len(parts)-1]
	}
	return filename
}

// findSpecReport selects the best matching spec report from the list of reports
// produced by RunSpec. It first looks for a report that was actually attempted
// (NumAttempts > 0), which covers passed/failed/panicked specs. If none is found
// (as happens with Pending or Skipped specs where Ginkgo never enters the
// execution loop), it falls back to the last report in the list.
func findSpecReport(reports types.SpecReports) types.SpecReport {
	var summary types.SpecReport
	for _, report := range reports {
		if report.NumAttempts > 0 {
			summary = report
		}
	}
	// Pending/Skipped specs have NumAttempts==0; fall back to the last report
	if summary.State == types.SpecStateInvalid && len(reports) > 0 {
		summary = reports[len(reports)-1]
	}
	return summary
}

func collectAdditionalFailures(errors *[]string, suffix string, failure types.Failure) {
	if failure.IsZero() {
		return
	}

	if len(failure.ForwardedPanic) > 0 {
		if len(failure.Location.FullStackTrace) > 0 {
			*errors = append(*errors, fmt.Sprintf("\n%s\n", failure.Location.FullStackTrace))
		}
		*errors = append(*errors, fmt.Sprintf("fail [%s:%d]: Test Panicked: %s%s", lastFilenameSegment(failure.Location.FileName), failure.Location.LineNumber, failure.ForwardedPanic, suffix))
	}
	*errors = append(*errors, fmt.Sprintf("fail [%s:%d] %s%s", lastFilenameSegment(failure.Location.FileName), failure.Location.LineNumber, failure.Message, suffix))

	if failure.AdditionalFailure != nil {
		collectAdditionalFailures(errors, "  ", failure.AdditionalFailure.Failure)
	}
}
