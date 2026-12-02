// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package gotesting

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/constants"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/gotesting/coverage"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/logs"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/utils"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/utils/net"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/utils/telemetry"
	"github.com/DataDog/dd-trace-go/v2/internal/locking"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

const (
	// testFramework represents the name of the testing framework.
	testFramework = "golang.org/pkg/testing"
)

var (
	// session represents the CI visibility test session.
	session integrations.TestSession

	// testInfos holds information about the instrumented tests.
	testInfos []*testingTInfo

	// benchmarkInfos holds information about the instrumented benchmarks.
	benchmarkInfos []*testingBInfo

	// modulesCountersMutex is a mutex to protect access to the modulesCounters map.
	modulesCountersMutex sync.Mutex

	// modulesCounters keeps track of the number of tests per module.
	modulesCounters = map[string]int{}

	// suitesCountersMutex is a mutex to protect access to the suitesCounters map.
	suitesCountersMutex sync.Mutex

	// suitesCounters keeps track of the number of tests per suite.
	suitesCounters = map[string]int{}

	// numOfTestsSkipped keeps track of the number of tests skipped by ITR.
	numOfTestsSkipped atomic.Uint64

	// chattyPrinterOnce ensures that the chatty printer is initialized only once.
	chattyPrinterOnce sync.Once

	// chatty is the global chatty printer used for debugging and verbose output.
	chatty *chattyPrinter

	testingMInstrumentationClaims = struct {
		mu      locking.Mutex
		claimed map[*testing.M]*testingMInstrumentationClaim
	}{claimed: make(map[*testing.M]*testingMInstrumentationClaim)}

	testingBuiltWithOrchestrion atomic.Bool
	testingMRunEpochCounter     atomic.Uint64
	testingMActiveHookEpoch     atomic.Pointer[testingMHookEpoch]
)

// testingMAbnormalExitCode is an internal-only sentinel passed to a finalizer
// when testing.M.Run unwinds through a panic. Native test exit codes cannot
// reach this negative value.
const testingMAbnormalExitCode = -1 << 30

type (
	testingMFinalizer func(exitCode int) int

	testingMHookEpoch struct {
		id      uint64
		active  atomic.Int64
		closing atomic.Bool
		drained chan struct{}
		once    sync.Once
	}

	testingMInstrumentationClaim struct {
		tests                map[string]func(*testing.T)
		benchmarks           map[string]func(*testing.B)
		fuzzTargets          map[string]func(*testing.F)
		fuzzEvents           *fuzzEventQueue
		examples             map[string]func()
		testDescriptors      *[]testing.InternalTest
		benchmarkDescriptors *[]testing.InternalBenchmark
		fuzzDescriptors      *[]testing.InternalFuzzTarget
		exampleDescriptors   *[]testing.InternalExample
		retired              bool
		stickyExitCode       int
		deferredFailure      bool
		failfastLatched      bool
	}

	// testIdentity represents the fully-qualified identity of a Go test or subtest.
	// It captures the module and suite where the test belongs, the base test name
	// (top-level test), the full hierarchical name reported by Go (including subtests),
	// and every individual path segment in order. This allows test management logic to
	// resolve configuration at any depth while still falling back to parent segments.
	testIdentity struct {
		ModuleName string
		SuiteName  string
		BaseName   string
		FullName   string
		Segments   []string
	}

	// commonInfo holds common information about tests and benchmarks.
	commonInfo struct {
		moduleName string
		suiteName  string
		testName   string
		identity   *testIdentity
		sourceFunc *runtime.Func
	}

	// testingTInfo holds information specific to tests.
	testingTInfo struct {
		commonInfo
		originalFunc func(*testing.T)
	}

	// testingBInfo holds information specific to benchmarks.
	testingBInfo struct {
		commonInfo
		originalFunc func(b *testing.B)
	}

	// M is a wrapper around testing.M to provide instrumentation.
	M testing.M
)

// newTestIdentity builds a testIdentity instance for the provided module, suite,
// and fully-qualified Go test name. The base name corresponds to the first path
// segment (the top-level test declared via testing.T.Run). The Segments slice
// always contains at least one entry so consumers can traverse parent levels.
func newTestIdentity(moduleName, suiteName, fullName string) *testIdentity {
	if fullName == "" {
		fullName = "<unknown>"
	}
	baseName, _ := topLevelTestName(fullName)
	segments := strings.Split(fullName, "/")
	return &testIdentity{
		ModuleName: moduleName,
		SuiteName:  suiteName,
		BaseName:   baseName,
		FullName:   fullName,
		Segments:   segments,
	}
}

// topLevelTestName returns the top-level test name without allocating. The
// boolean reports whether fullName itself identifies a top-level test.
func topLevelTestName(fullName string) (string, bool) {
	if topLevelName, _, found := strings.Cut(fullName, "/"); found {
		return topLevelName, false
	}
	return fullName, true
}

type testManagementMatchKind int

const (
	testManagementMatchNone testManagementMatchKind = iota
	testManagementMatchExact
	testManagementMatchAncestor
)

type testingMClaimDisposition uint8

const (
	testingMClaimOwner testingMClaimDisposition = iota
	testingMClaimActiveConflict
	testingMClaimRetiredNative
)

func claimTestingMInstrumentation(m *testing.M) (*testingMInstrumentationClaim, testingMClaimDisposition) {
	if m == nil {
		return &testingMInstrumentationClaim{}, testingMClaimOwner
	}
	testingMInstrumentationClaims.mu.Lock()
	defer testingMInstrumentationClaims.mu.Unlock()
	if claim := testingMInstrumentationClaims.claimed[m]; claim != nil {
		if claim.retired {
			return claim, testingMClaimRetiredNative
		}
		return claim, testingMClaimActiveConflict
	}
	claim := &testingMInstrumentationClaim{}
	testingMInstrumentationClaims.claimed[m] = claim
	return claim, testingMClaimOwner
}

func markTestingBuiltWithOrchestrion() {
	testingBuiltWithOrchestrion.Store(true)
}

func isTestingBuiltWithOrchestrion() bool {
	return testingBuiltWithOrchestrion.Load()
}

func activateTestingMHookEpoch(epoch uint64) func() {
	if epoch == 0 {
		epoch = testingMRunEpochCounter.Add(1)
	}
	state := &testingMHookEpoch{id: epoch, drained: make(chan struct{})}
	testingMActiveHookEpoch.Store(state)
	return func() {
		state.closing.Store(true)
		testingMActiveHookEpoch.CompareAndSwap(state, nil)
		state.signalDrained()
		<-state.drained
	}
}

func acquireOrchestrionTestingHook() (func(), bool) {
	if !isTestingBuiltWithOrchestrion() {
		return func() {}, true
	}
	state := testingMActiveHookEpoch.Load()
	if state == nil {
		return nil, false
	}
	release, ok := state.acquire()
	if !ok {
		return nil, false
	}
	if testingMActiveHookEpoch.Load() != state {
		release()
		return nil, false
	}
	return release, true
}

func (e *testingMHookEpoch) acquire() (func(), bool) {
	if e.closing.Load() {
		return nil, false
	}
	e.active.Add(1)
	if e.closing.Load() {
		e.release()
		return nil, false
	}
	return e.release, true
}

func (e *testingMHookEpoch) release() {
	if e.active.Add(-1) < 0 {
		panic("negative Orchestrion testing hook lease count")
	}
	e.signalDrained()
}

func (e *testingMHookEpoch) signalDrained() {
	if e.closing.Load() && e.active.Load() == 0 {
		e.once.Do(func() { close(e.drained) })
	}
}

func instrumentTestingMWithOptions(m *testing.M, wrapperOpts additionalFeatureWrapperOptions) (bool, testingMFinalizer) {
	if isProcessRetryChild() {
		cfg, err := bootstrapProcessRetryChild()
		if err != nil {
			reason := processRetryChildConfigErrorReason(err)
			log.Debug("civisibility: process retry child config error: %s", reason)
			writeInvalidProcessRetryChildConfigResult(cfg, reason)
			if !disableProcessRetryChildExecution(m) {
				hardStopInvalidProcessRetryChild("testing_m_reflection_drift")
			}
			return false, failureTestingMFinalizer
		}
		return instrumentProcessRetryChild(m, cfg)
	}
	if testingFuzzWorkerActive() {
		return true, identityTestingMFinalizer
	}
	claim, disposition := claimTestingMInstrumentation(m)
	switch disposition {
	case testingMClaimActiveConflict:
		return false, failureTestingMFinalizer
	case testingMClaimRetiredNative:
		return retiredTestingMDisposition(claim)
	}

	atomic.StoreInt32(&ciVisibilityEnabledValue, -1)
	if !isCiVisibilityEnabled() || !testing.Testing() {
		retireTestingMInstrumentation(m, claim)
		return true, identityTestingMFinalizer
	}
	if wrapperOpts.mRunEpoch == 0 {
		wrapperOpts.mRunEpoch = testingMRunEpochCounter.Add(1)
	}
	releaseHookEpoch := activateTestingMHookEpoch(wrapperOpts.mRunEpoch)

	log.Debug("instrumentTestingM: initializing CI Visibility for testing.M")

	integrations.EnsureCiVisibilityInitialization()
	wrapperOpts.retryAttemptObserveOutput = logs.IsEnabled()

	session = integrations.CreateTestSession(integrations.WithTestSessionFramework(testFramework, runtime.Version()))
	if targets := getInternalFuzzTargetArray(m); targets != nil && len(*targets) > 0 {
		claim.fuzzEvents = &fuzzEventQueue{}
		if !integrations.TryPushCiVisibilityPreCloseAction(claim.fuzzEvents.finish) {
			log.Debug("instrumentTestingM: fuzz event shutdown registration rejected; keeping immediate reporting")
			claim.fuzzEvents = nil
		}
	}
	processModeEnabled := snapshotProcessRetryWrapperOptions(&wrapperOpts)
	if processModeEnabled && !registerProcessRetryShutdownAction() {
		log.Debug("instrumentTestingM: process retry shutdown action registration failed; falling back to in-process retries")
		wrapperOpts.processRetryAllowed = false
	}
	if processModeEnabled && wrapperOpts.processRetryAllowed {
		wrapperOpts.processRetryLaunchTemplate = captureProcessRetryLaunchTemplate()
		coordinator := newProcessRetryCoordinator(retryAttemptFailfastEnabled, runDeferredProcessRetryAttempt)
		if registerProcessRetryCoordinator(coordinator) {
			wrapperOpts.processRetryCoordinator = coordinator
		} else {
			log.Debug("instrumentTestingM: deferred process retry coordinator registration rejected")
		}
	}

	coverageInitialized := false
	settings := integrations.GetSettings()
	var knownTests *net.KnownTestsResponseData
	if settings != nil && settings.EarlyFlakeDetection.Enabled && settings.EarlyFlakeDetection.FaultySessionThreshold != nil {
		threshold := *settings.EarlyFlakeDetection.FaultySessionThreshold
		if threshold > 0 && threshold < 100 {
			knownTests = integrations.GetKnownTests()
		}
	}
	wrapperOpts.efdFaultySessionGuard = newEarlyFlakeDetectionFaultySession(settings, knownTests)
	if settings != nil {
		if settings.CodeCoverage {
			coverage.InitializeCoverage(m, true)
			coverageInitialized = true
		}
		if settings.TestManagement.Enabled && internal.BoolEnv(constants.CIVisibilityTestManagementEnabledEnvironmentVariable, true) {
			session.SetTag(constants.TestManagementEnabled, "true")
		}
	}

	if !coverageInitialized && testing.CoverMode() != "" {
		coverage.InitializeCoverage(m, false)
	}
	if processModeEnabled && quarantinedRaceProcessSupported() &&
		settings != nil && settings.TestManagement.Enabled && internal.BoolEnv(constants.CIVisibilityTestManagementEnabledEnvironmentVariable, true) {
		wrapperOpts.quarantinedRaceProcess = newQuarantinedRaceProcessContext(
			wrapperOpts.processRetryLaunchTemplate,
			wrapperOpts.mRunEpoch,
			wrapperOpts.mRunInvocations,
			settings.TestManagement.AttemptToFixRetries,
		)
	}

	ddm := (*M)(m)

	ddm.instrumentInternalTests(getInternalTestArray(m), wrapperOpts, claim)
	ddm.instrumentInternalFuzzTargets(getInternalFuzzTargetArray(m), claim)
	ddm.instrumentInternalExamples(getInternalExampleArray(m), claim)

	for _, v := range os.Args {
		if strings.Contains(v, "-bench") || strings.Contains(v, "test.bench") {
			ddm.instrumentInternalBenchmarks(getInternalBenchmarkArray(m), claim)
			break
		}
	}

	return true, func(exitCode int) int {
		abnormalExit := exitCode == testingMAbnormalExitCode
		if abnormalExit {
			exitCode = processRetryFailureExitCode
		}
		var deferredTerminalPanic any
		if wrapperOpts.processRetryCoordinator != nil {
			var summary processRetryCoordinatorSummary
			if abnormalExit {
				summary = wrapperOpts.processRetryCoordinator.abort()
			} else {
				summary = wrapperOpts.processRetryCoordinator.drain(exitCode)
			}
			exitCode = summary.exitCode
			if !abnormalExit {
				deferredTerminalPanic = summary.terminalPanic
			}
			recordTestingMDeferredDisposition(claim, summary)
		}
		markEFDSessionFaultyIfNeeded(wrapperOpts.efdFaultySessionGuard)
		if claim.fuzzEvents != nil {
			if abnormalExit {
				claim.fuzzEvents.finish()
			} else {
				claim.fuzzEvents.finishAfterNativeRun()
			}
		}
		retireTestingMInstrumentation(m, claim)
		releaseHookEpoch()
		log.Debug("instrumentTestingM: finished with exit code: %d", exitCode)
		var closeOptions []integrations.TestSessionCloseOption
		if claim.instrumentedAllWorkloads() {
			closeOptions = append(closeOptions, integrations.WithTestSessionSkipIfEmpty())
		}

		if testing.CoverMode() != "" {
			isolatedCoverageMerged, err := coverage.FinalizeProcessCoverageProfiles()
			cov, corrected, publishCoverage := 0.0, false, true
			if err != nil {
				log.Error("civisibility.cov: failed to merge isolated process coverage: %s", err.Error()) //errtrack:ignore failure is surfaced through the test process exit
				exitCode = processRetryFailureExitCode
			} else {
				cov, corrected, publishCoverage = finalizeITRCoverageBackfill()
				uploadFinalCoverageReport(settings)
			}
			if err != nil || !publishCoverage {
				session.Close(exitCode, closeOptions...)
				coverage.CleanupRuntimeCoverageSnapshot()
				integrations.ExitCiVisibility()
				if deferredTerminalPanic != nil {
					panic(deferredTerminalPanic)
				}
				return exitCode
			}
			if isolatedCoverageMerged || !corrected {
				cov = coverage.GetCoverage()
			}
			if cov == 0 {
				cov = testing.Coverage()
			}

			coveragePercentage := cov * 100
			session.SetTag(constants.CodeCoveragePercentageOfTotalLines, coveragePercentage)
		}

		session.Close(exitCode, closeOptions...)
		coverage.CleanupRuntimeCoverageSnapshot()

		integrations.ExitCiVisibility()
		if deferredTerminalPanic != nil {
			panic(deferredTerminalPanic)
		}
		return exitCode
	}
}

func recordTestingMDeferredDisposition(claim *testingMInstrumentationClaim, summary processRetryCoordinatorSummary) {
	if claim == nil || !summary.deferredFailed {
		return
	}
	testingMInstrumentationClaims.mu.Lock()
	defer testingMInstrumentationClaims.mu.Unlock()
	claim.deferredFailure = true
	claim.stickyExitCode = mergeDeferredProcessRetryExitCode(claim.stickyExitCode, true)
	claim.failfastLatched = claim.failfastLatched || summary.failfast
}

// instrumentedAllWorkloads reports whether every workload that testing.M.Run
// could execute was wrapped to create a module, so a session that closes
// without modules ran nothing. Benchmarks are wrapped only when os.Args selects
// them, but TestMain or a flag callback can set test.bench too. Unwrapped
// benchmarks count as possibly run if the flag has a value or was ever set,
// since a later flag.Set may have cleared it.
func (c *testingMInstrumentationClaim) instrumentedAllWorkloads() bool {
	if c.testDescriptors == nil || c.fuzzDescriptors == nil || c.exampleDescriptors == nil {
		return false
	}
	if c.benchmarkDescriptors != nil {
		return true
	}
	if bench := flag.Lookup("test.bench"); bench == nil || bench.Value.String() != "" {
		return false
	}
	benchSet := false
	flag.Visit(func(f *flag.Flag) { benchSet = benchSet || f.Name == "test.bench" })
	return !benchSet
}

func retiredTestingMDisposition(claim *testingMInstrumentationClaim) (bool, testingMFinalizer) {
	failfastEnabled := retryAttemptFailfastEnabled()
	testingMInstrumentationClaims.mu.Lock()
	stickyExitCode := claim.stickyExitCode
	if claim.deferredFailure && failfastEnabled {
		claim.failfastLatched = true
	}
	latched := claim.failfastLatched
	testingMInstrumentationClaims.mu.Unlock()
	finalize := func(exitCode int) int {
		if exitCode == 0 && stickyExitCode != 0 {
			return stickyExitCode
		}
		return exitCode
	}
	return !latched, finalize
}

func identityTestingMFinalizer(exitCode int) int {
	return exitCode
}

func failureTestingMFinalizer(int) int {
	return processRetryFailureExitCode
}

func uploadFinalCoverageReport(settings *net.SettingsResponseData) {
	if settings == nil {
		log.Debug("instrumentTestingM: coverage report upload skipped because settings are unavailable")
		return
	}
	if !settings.CoverageReportUploadEnabled {
		log.Debug("instrumentTestingM: coverage report upload disabled by settings")
		return
	}

	var report bytes.Buffer
	if err := coverage.WriteLCOVReport(&report); err != nil {
		log.Debug("instrumentTestingM: failed to create LCOV coverage report: %s", err.Error())
		return
	}
	if report.Len() == 0 {
		log.Debug("instrumentTestingM: LCOV coverage report is empty; skipping upload")
		return
	}
	log.Debug("instrumentTestingM: uploading LCOV coverage report [report_bytes:%d]", report.Len())

	client := net.NewClientForCoverageReportUpload()
	if client == nil {
		log.Debug("instrumentTestingM: coverage report upload client is unavailable")
		return
	}
	if closer, ok := client.(interface{ CloseIdleConnections() }); ok {
		defer closer.CloseIdleConnections()
	}
	if err := client.SendCoverageReport(&report, net.FormatLCOV); err != nil {
		log.Debug("instrumentTestingM: failed to upload coverage report: %s", err.Error())
	}
}

// Run initializes CI Visibility, instruments tests and benchmarks, and runs them.
func (ddm *M) Run() (exitCode int) {
	m := (*testing.M)(ddm)
	if isTestingBuiltWithOrchestrion() {
		return m.Run()
	}
	if isProcessRetryChild() {
		return runProcessRetryChild(m)
	}

	proceed, exitFn := instrumentTestingMWithOptions(m, processRetryDeferredWrapperOptions())
	if !proceed {
		return exitFn(processRetryFailureExitCode)
	}

	defer func() {
		if panicData := recover(); panicData != nil {
			_ = exitFn(testingMAbnormalExitCode)
			panic(panicData)
		}
		exitCode = exitFn(exitCode)
	}()
	exitCode = m.Run()
	return
}

func processRetryLegacyWrapperOptions() additionalFeatureWrapperOptions {
	return additionalFeatureWrapperOptions{}
}

func processRetryDeferredWrapperOptions() additionalFeatureWrapperOptions {
	return additionalFeatureWrapperOptions{
		processRetryAllowed: true,
	}
}

func snapshotProcessRetryWrapperOptions(options *additionalFeatureWrapperOptions) bool {
	if options == nil || !options.processRetryAllowed {
		return false
	}
	options.parallelEFDAllowed = internal.BoolEnv(constants.CIVisibilityInternalParallelEarlyFlakeDetectionEnabled, false)
	if !processRetryModeEnabledFromEnv() {
		return false
	}
	if options.mRunEpoch == 0 {
		options.mRunEpoch = testingMRunEpochCounter.Add(1)
	}
	if options.mRunInvocations == nil {
		options.mRunInvocations = &atomic.Uint64{}
	}
	if options.processRetryFuzzGuard == nil {
		options.processRetryFuzzGuard = &processRetryFuzzGuardSnapshot{evaluate: processRetryFuzzActive}
	}
	return true
}

// instrumentInternalTests instruments the internal tests for CI visibility.
func (ddm *M) instrumentInternalTests(internalTests *[]testing.InternalTest, wrapperOpts additionalFeatureWrapperOptions, claim *testingMInstrumentationClaim) {
	if internalTests == nil {
		return
	}
	if claim != nil {
		claim.testDescriptors = internalTests
	}

	settings := integrations.GetSettings()
	itrState := newITRState(settings)

	testInfos = make([]*testingTInfo, len(*internalTests))
	for idx, test := range *internalTests {
		moduleName, suiteName := utils.GetModuleAndSuiteName(reflect.Indirect(reflect.ValueOf(test.F)).Pointer())
		identity := newTestIdentity(moduleName, suiteName, test.Name)
		testInfo := &testingTInfo{
			originalFunc: test.F,
			commonInfo: commonInfo{
				moduleName: moduleName,
				suiteName:  suiteName,
				testName:   test.Name,
				identity:   identity,
			},
		}

		addModulesCounters(moduleName, 1)

		addSuitesCounters(suiteName, 1)

		testInfos[idx] = testInfo
	}
	itrState.validateCoverageBackfillScope(testInfos)

	if settings != nil && settings.ItrEnabled {
		coverageEnabled := coverage.CanCollectPerTestCoverage()
		session.SetTag(constants.CodeCoverageEnabled, strconv.FormatBool(coverageEnabled))
		testsSkippingEnabled := strconv.FormatBool(itrState.testsSkippingEnabled())
		session.SetTag(constants.ITRTestsSkippingEnabled, testsSkippingEnabled)
		utils.AddCITagsMap(map[string]string{constants.ITRTestsSkippingEnabled: testsSkippingEnabled})

		if itrState.testsSkippingEnabled() {
			session.SetTag(constants.ITRTestsSkippingType, "test")

			if itrState.hasSkippableTests() {
				session.SetTag(constants.ITRTestsSkipped, "false")
			}
		}
	}

	newTestArray := make([]testing.InternalTest, len(*internalTests))
	for idx, testInfo := range testInfos {
		instrumented := ddm.executeInternalTest(testInfo, wrapperOpts)
		newTestArray[idx] = testing.InternalTest{
			Name: testInfo.testName,
			F:    instrumented,
		}
		if claim != nil {
			if claim.tests == nil {
				claim.tests = make(map[string]func(*testing.T), len(testInfos))
			}
			claim.tests[testInfo.testName] = testInfo.originalFunc
		}
	}
	*internalTests = newTestArray
}

// executeInternalTest wraps the original test function to include CI visibility instrumentation.
func (ddm *M) executeInternalTest(testInfo *testingTInfo, wrapperOpts additionalFeatureWrapperOptions) func(*testing.T) {
	originalFunc := runtime.FuncForPC(reflect.Indirect(reflect.ValueOf(testInfo.originalFunc)).Pointer())
	testInfo.commonInfo.sourceFunc = originalFunc

	settings := integrations.GetSettings()
	coverageEnabled := coverage.CanCollectPerTestCoverage()
	testIsNew := true

	if settings.KnownTestsEnabled {
		testIsKnown, testKnownDataOk := isKnownTest(&testInfo.commonInfo)
		testIsNew = testKnownDataOk && !testIsKnown
	} else {
		testIsNew = false
	}

	instrumentedFunc := func(t *testing.T) {
		t.Helper()

		execMeta := getTestMetadata(t)
		if execMeta == nil {
			execMeta = createTestMetadata(t, nil)
			defer deleteTestMetadata(t)
		}
		execMeta.identity = testInfo.identity
		execMeta.quarantinedRaceProcess = wrapperOpts.quarantinedRaceProcess

		module := session.GetOrCreateModule(testInfo.moduleName)
		suite := module.GetOrCreateSuite(testInfo.suiteName)
		test := suite.CreateTest(testInfo.testName)
		test.SetTestFunc(originalFunc)

		execMeta.isANewTest = execMeta.isANewTest || testIsNew

		cancelExecution := setTestTagsFromExecutionMetadata(test, execMeta)
		if cancelExecution {
			if !execMeta.hasAdditionalFeatureWrapper {
				checkModuleAndSuite(module, suite)
			}
			return
		}

		itrDecision := currentITRState().decisionFor(testInfo, execMeta, test.Context().Value(constants.TestUnskippable) == true)
		if itrDecision.skip {
			test.SetTag(constants.TestSkippedByITR, "true")
			test.SetTag(constants.TestFinalStatus, constants.TestStatusSkip)
			test.Close(integrations.ResultStatusSkip, integrations.WithTestSkipReason(constants.SkippedByITRReason))
			telemetry.ITRSkipped(telemetry.TestEventType)
			currentITRState().markActualSkip()
			session.SetTag(constants.ITRTestsSkipped, "true")
			session.SetTag(constants.ITRTestsSkippingCount, numOfTestsSkipped.Add(1))
			if !execMeta.hasAdditionalFeatureWrapper {
				checkModuleAndSuite(module, suite)
			}
			t.Skip(constants.SkippedByITRReason)
			return
		}
		if itrDecision.forcedRun {
			execMeta.isItrForcedRun = true
			test.SetTag(constants.TestForcedToRun, "true")
			telemetry.ITRForcedRun(telemetry.TestEventType)
		}

		var tCoverage coverage.TestCoverage
		var tParentOldBarrier chan bool
		if shouldCollectExecutionCoverage(coverageEnabled, execMeta) && coverage.CanCollect() {
			testFile, _ := originalFunc.FileLine(originalFunc.Entry())
			tCoverage = coverage.NewTestCoverage(
				session.SessionID(),
				module.ModuleID(),
				suite.SuiteID(),
				test.TestID(),
				testFile)

			tParent := getTestParentPrivateFields(t)
			if tParent != nil && tParent.barrier != nil {
				tParentOldBarrier = *tParent.barrier
				*tParent.barrier = nil
			}
		}

		instrumentChattyPrinter(t)

		startTime := time.Now()
		bodyReturned := false
		defer func() {
			r := recover()
			bodyDuration := time.Since(startTime)

			if tCoverage != nil {
				// Collect coverage after test execution so we can calculate the diff comparing to the baseline.
				tCoverage.CollectCoverageAfterTestExecution()

				// now we restore the original parent barrier
				tParent := getTestParentPrivateFields(t)
				if tParent != nil && tParent.barrier != nil {
					*tParent.barrier = tParentOldBarrier
				}
			}

			if execMeta.usesFreshRetryAttemptRuntime {
				bodyTerminal := r
				bodyStack := ""
				if bodyTerminal != nil {
					bodyStack = utils.GetStacktrace(1)
				}
				execMeta.retryAttemptFinalizer = func(result retryAttemptResult) {
					terminal := bodyTerminal
					terminalStack := bodyStack
					if result.panicData != nil {
						terminal = result.panicData
						terminalStack = string(result.panicStack)
					}
					if result.cleanupPanicData != nil {
						terminal = result.cleanupPanicData
						terminalStack = string(result.cleanupPanicStack)
					}
					logFreshRetryAttemptState("finalize_runm", t, result)
					finalizeInstrumentedTestExecution(t, execMeta, test, suite, module, result.duration, result.output, terminal, terminalStack, true)
				}
				if r != nil {
					panic(r)
				}
				return
			}

			unexpectedTermination := r == nil && processRetryUnexpectedTestTermination(t, bodyReturned)
			duration := runAndApplyTestCleanupWithDuration(t, execMeta, bodyDuration)
			if unexpectedTermination {
				r = unexpectedTestTerminationMessage
			}
			terminalStack := ""
			if r != nil {
				terminalStack = utils.GetStacktrace(1)
			}
			finalizeInstrumentedTestExecution(t, execMeta, test, suite, module, duration, nil, r, terminalStack, true)
			if r != nil && !execMeta.hasAdditionalFeatureWrapper {
				checkModuleAndSuite(module, suite)
				integrations.ExitCiVisibility()
				panic(r)
			}
			if r == nil && !execMeta.hasAdditionalFeatureWrapper {
				checkModuleAndSuite(module, suite)
			}
		}()

		if tCoverage != nil {
			tCoverage.CollectCoverageBeforeTestExecution()
		}

		if !execMeta.suppressUserTestBody {
			testInfo.originalFunc(t)
		}
		bodyReturned = true
	}

	setInstrumentationMetadata(runtime.FuncForPC(reflect.Indirect(reflect.ValueOf(instrumentedFunc)).Pointer()), &instrumentationMetadata{IsInternal: true})

	return applyAdditionalFeaturesToTestFunc(instrumentedFunc, &testInfo.commonInfo, nil, wrapperOpts)
}

func shouldCollectExecutionCoverage(coverageEnabled bool, execMeta *testExecutionMetadata) bool {
	return coverageEnabled && (execMeta == nil || !execMeta.isARetry && !execMeta.suppressCoverageCollection)
}

// instrumentInternalBenchmarks instruments the internal benchmarks for CI visibility.
func (ddm *M) instrumentInternalBenchmarks(internalBenchmarks *[]testing.InternalBenchmark, claim *testingMInstrumentationClaim) {
	if internalBenchmarks == nil {
		return
	}
	if claim != nil {
		claim.benchmarkDescriptors = internalBenchmarks
	}

	// Extract info from internal benchmarks
	benchmarkInfos = make([]*testingBInfo, len(*internalBenchmarks))
	for idx, benchmark := range *internalBenchmarks {
		moduleName, suiteName := utils.GetModuleAndSuiteName(reflect.Indirect(reflect.ValueOf(benchmark.F)).Pointer())
		identity := newTestIdentity(moduleName, suiteName, benchmark.Name)
		benchmarkInfo := &testingBInfo{
			originalFunc: benchmark.F,
			commonInfo: commonInfo{
				moduleName: moduleName,
				suiteName:  suiteName,
				testName:   benchmark.Name,
				identity:   identity,
			},
		}

		// Increment the test count in the module.
		addModulesCounters(moduleName, 1)

		// Increment the test count in the suite.
		addSuitesCounters(suiteName, 1)

		benchmarkInfos[idx] = benchmarkInfo
	}

	// Create a new instrumented internal benchmarks
	newBenchmarkArray := make([]testing.InternalBenchmark, len(*internalBenchmarks))
	for idx, benchmarkInfo := range benchmarkInfos {
		instrumented := ddm.executeInternalBenchmark(benchmarkInfo)
		newBenchmarkArray[idx] = testing.InternalBenchmark{
			Name: benchmarkInfo.testName,
			F:    instrumented,
		}
		if claim != nil {
			if claim.benchmarks == nil {
				claim.benchmarks = make(map[string]func(*testing.B), len(benchmarkInfos))
			}
			claim.benchmarks[benchmarkInfo.testName] = benchmarkInfo.originalFunc
		}
	}

	*internalBenchmarks = newBenchmarkArray
}

func restoreTestingMWorkloads(m *testing.M, claim *testingMInstrumentationClaim) {
	if m == nil || claim == nil {
		return
	}
	restoreTestingMTests(claim.testDescriptors, claim.tests)
	restoreTestingMBenchmarks(claim.benchmarkDescriptors, claim.benchmarks)
	restoreTestingMFuzzTargets(claim.fuzzDescriptors, claim.fuzzTargets)
	restoreTestingMExamples(claim.exampleDescriptors, claim.examples)
}

func retireTestingMInstrumentation(m *testing.M, claim *testingMInstrumentationClaim) {
	if claim == nil {
		return
	}
	testingMInstrumentationClaims.mu.Lock()
	defer testingMInstrumentationClaims.mu.Unlock()
	if m != nil && testingMInstrumentationClaims.claimed[m] != claim {
		return
	}
	if claim.retired {
		return
	}
	restoreTestingMWorkloads(m, claim)
	claim.retired = true
}

func restoreTestingMTests(tests *[]testing.InternalTest, originals map[string]func(*testing.T)) {
	if tests == nil || len(originals) == 0 {
		return
	}
	for idx := range *tests {
		if original, ok := originals[(*tests)[idx].Name]; ok {
			(*tests)[idx].F = original
		}
	}
}

func restoreTestingMBenchmarks(benchmarks *[]testing.InternalBenchmark, originals map[string]func(*testing.B)) {
	if benchmarks == nil || len(originals) == 0 {
		return
	}
	for idx := range *benchmarks {
		if original, ok := originals[(*benchmarks)[idx].Name]; ok {
			(*benchmarks)[idx].F = original
		}
	}
}

func restoreTestingMFuzzTargets(fuzzTargets *[]testing.InternalFuzzTarget, originals map[string]func(*testing.F)) {
	if fuzzTargets == nil || len(originals) == 0 {
		return
	}
	for idx := range *fuzzTargets {
		if original, ok := originals[(*fuzzTargets)[idx].Name]; ok {
			(*fuzzTargets)[idx].Fn = original
		}
	}
}

func restoreTestingMExamples(examples *[]testing.InternalExample, originals map[string]func()) {
	if examples == nil || len(originals) == 0 {
		return
	}
	for idx := range *examples {
		if original, ok := originals[(*examples)[idx].Name]; ok {
			(*examples)[idx].F = original
		}
	}
}

// executeInternalBenchmark wraps the original benchmark function to include CI visibility instrumentation.
func (ddm *M) executeInternalBenchmark(benchmarkInfo *testingBInfo) func(*testing.B) {
	originalFunc := runtime.FuncForPC(reflect.Indirect(reflect.ValueOf(benchmarkInfo.originalFunc)).Pointer())

	settings := integrations.GetSettings()
	testIsNew := true

	// Check if the test is known
	if settings.KnownTestsEnabled {
		testIsKnown, testKnownDataOk := isKnownTest(&benchmarkInfo.commonInfo)
		testIsNew = testKnownDataOk && !testIsKnown
	} else {
		// We don't mark any test as new if the feature is disabled
		testIsNew = false
	}

	instrumentedInternalFunc := func(b *testing.B) {

		pBench := getBenchmarkPrivateFields(b)
		if pBench != nil {
			pBench.AddLevel(-1)
		}

		startTime := time.Now()
		module := session.GetOrCreateModule(benchmarkInfo.moduleName, integrations.WithTestModuleStartTime(startTime))
		suite := module.GetOrCreateSuite(benchmarkInfo.suiteName, integrations.WithTestSuiteStartTime(startTime))
		test := suite.CreateTest(benchmarkInfo.testName, integrations.WithTestStartTime(startTime))
		test.SetTestFunc(originalFunc)

		if testIsNew {
			test.SetTag(constants.TestIsNew, "true")
		}

		var iPfOfB *benchmarkPrivateFields
		var recoverFunc *func(r any)
		instrumentedFunc := func(b *testing.B) {
			b.StopTimer()

			defer func() {
				if r := recover(); r != nil {
					// Handle panic if it occurs during benchmark execution.
					if recoverFunc != nil {
						fn := *recoverFunc
						fn(r)
					}
					panic(r)
				}
			}()

			b.ReportAllocs()

			iPfOfB = getBenchmarkPrivateFields(b)
			if iPfOfB == nil {
				panic("failed to get private fields of the inner testing.B")
			}

			if iPfOfB.benchFunc == nil {
				panic("failed to get the original benchmark function")
			}
			*iPfOfB.benchFunc = benchmarkInfo.originalFunc

			execMeta := getTestMetadata(b)
			if execMeta == nil {
				execMeta = createTestMetadata(b, nil)
				defer deleteTestMetadata(b)
			}

			execMeta.test = test

			b.ResetTimer()
			b.StartTimer()
			benchmarkInfo.originalFunc(b)
		}

		setCiVisibilityBenchmarkFunc(runtime.FuncForPC(reflect.Indirect(reflect.ValueOf(instrumentedFunc)).Pointer()))
		b.Run(b.Name(), instrumentedFunc)

		endTime := time.Now()
		results := iPfOfB.result

		test.SetBenchmarkData("duration", map[string]any{
			"run":  results.N,
			"mean": results.NsPerOp(),
		})
		test.SetBenchmarkData("memory_total_operations", map[string]any{
			"run":            results.N,
			"mean":           results.AllocsPerOp(),
			"statistics.max": results.MemAllocs,
		})
		test.SetBenchmarkData("mean_heap_allocations", map[string]any{
			"run":  results.N,
			"mean": results.AllocedBytesPerOp(),
		})
		test.SetBenchmarkData("total_heap_allocations", map[string]any{
			"run":  results.N,
			"mean": iPfOfB.result.MemBytes,
		})
		if len(results.Extra) > 0 {
			mapConverted := map[string]any{}
			for k, v := range results.Extra {
				mapConverted[k] = v
			}
			test.SetBenchmarkData("extra", mapConverted)
		}

		panicFunc := func(r any) {
			test.SetError(integrations.WithErrorInfo("panic", fmt.Sprint(r), utils.GetStacktrace(1)))
			suite.SetTag(ext.Error, true)
			module.SetTag(ext.Error, true)
			test.Close(integrations.ResultStatusFail)
			checkModuleAndSuite(module, suite)
			integrations.ExitCiVisibility()
		}
		recoverFunc = &panicFunc

		if iPfOfB.B.Failed() {
			test.SetTag(ext.Error, true)
			suite.SetTag(ext.Error, true)
			module.SetTag(ext.Error, true)
			test.Close(integrations.ResultStatusFail, integrations.WithTestFinishTime(endTime))
		} else if iPfOfB.B.Skipped() {
			test.Close(integrations.ResultStatusSkip, integrations.WithTestFinishTime(endTime))
		} else {
			test.Close(integrations.ResultStatusPass, integrations.WithTestFinishTime(endTime))
		}

		checkModuleAndSuite(module, suite)
	}
	setCiVisibilityBenchmarkFunc(originalFunc)
	setCiVisibilityBenchmarkFunc(runtime.FuncForPC(reflect.Indirect(reflect.ValueOf(instrumentedInternalFunc)).Pointer()))
	return instrumentedInternalFunc
}

// RunM runs the tests and benchmarks using CI visibility.
func RunM(m *testing.M) int {
	return (*M)(m).Run()
}

// checkModuleAndSuite checks and closes the modules and suites if all tests are executed.
func checkModuleAndSuite(module integrations.TestModule, suite integrations.TestSuite) {
	// If all tests in a suite has been executed we can close the suite
	if addSuitesCounters(suite.Name(), -1) <= 0 {
		suite.Close()
	}

	// If all tests in a module has been executed we can close the module
	if addModulesCounters(module.Name(), -1) <= 0 {
		module.Close()
	}
}

// addSuitesCounters increments the suite counters for a given suite name.
func addSuitesCounters(suiteName string, delta int) int {
	suitesCountersMutex.Lock()
	defer suitesCountersMutex.Unlock()
	nValue := suitesCounters[suiteName] + delta
	suitesCounters[suiteName] = nValue
	return nValue
}

// addModulesCounters increments the module counters for a given module name.
func addModulesCounters(moduleName string, delta int) int {
	modulesCountersMutex.Lock()
	defer modulesCountersMutex.Unlock()
	nValue := modulesCounters[moduleName] + delta
	modulesCounters[moduleName] = nValue
	return nValue
}

// isKnownTest checks if a test is a known test or a new one
func isKnownTest(testInfo *commonInfo) (isKnown bool, hasKnownData bool) {
	knownTestsData := integrations.GetKnownTests()
	if knownTestsData != nil && len(knownTestsData.Tests) > 0 {
		// Check if the test is a known test or a new one
		if knownSuites, ok := knownTestsData.Tests[testInfo.moduleName]; ok {
			if knownTests, ok := knownSuites[testInfo.suiteName]; ok {
				return slices.Contains(knownTests, testInfo.testName), true
			}
		}

		return false, true
	}

	return false, false
}

// getTestManagementData retrieves the test management data for a test identity.
// It returns the matched properties, the type of match, and a flag indicating whether
// test-management data exists for the containing module/suite.
func getTestManagementData(identity *testIdentity) (data *net.TestManagementTestsResponseDataTestPropertiesAttributes, matchKind testManagementMatchKind, hasTestManagementData bool) {
	testManagementData := integrations.GetTestManagementTestsData()
	return matchTestManagementData(identity, testManagementData)
}

// matchTestManagementData finds the best-matching test-management directive for a given identity within the provided dataset.
func matchTestManagementData(identity *testIdentity, modules *net.TestManagementTestsResponseDataModules) (data *net.TestManagementTestsResponseDataTestPropertiesAttributes, matchKind testManagementMatchKind, hasTestManagementData bool) {
	if identity == nil || modules == nil || len(modules.Modules) == 0 {
		return nil, testManagementMatchNone, false
	}

	module, ok := modules.Modules[identity.ModuleName]
	if !ok {
		return nil, testManagementMatchNone, true
	}

	suite, ok := module.Suites[identity.SuiteName]
	if !ok {
		return nil, testManagementMatchNone, true
	}

	if len(suite.Tests) == 0 {
		return nil, testManagementMatchNone, true
	}

	for i := len(identity.Segments); i > 0; i-- {
		candidate := strings.Join(identity.Segments[:i], "/")
		if test, ok := suite.Tests[candidate]; ok {
			kind := testManagementMatchExact
			if candidate != identity.FullName {
				kind = testManagementMatchAncestor
			}
			return &test.Properties, kind, true
		}
	}

	return nil, testManagementMatchNone, true
}

// setTestTagsFromExecutionMetadata sets the test tags from the execution metadata.
func setTestTagsFromExecutionMetadata(test integrations.Test, execMeta *testExecutionMetadata) (cancelExecution bool) {
	cancelExecution = setTestTagsFromExecutionMetadataNoClose(test, execMeta)
	if cancelExecution {
		test.Close(integrations.ResultStatusSkip, integrations.WithTestSkipReason(constants.TestDisabledSkipReason))
	}
	return cancelExecution
}

func setTestTagsFromExecutionMetadataNoClose(test integrations.Test, execMeta *testExecutionMetadata) (cancelExecution bool) {
	settings := integrations.GetSettings()

	execMeta.test = test
	if execMeta.identity != nil && len(execMeta.identity.Segments) > 1 {
		log.Debug("setTestTagsFromExecutionMetadata assigned test for %s", execMeta.identity.FullName)
	}

	if execMeta.isANewTest {
		test.SetTag(constants.TestIsNew, "true")
	}

	execMeta.isAModifiedTest = execMeta.isAModifiedTest || (settings.ImpactedTestsEnabled && test.Context().Value(constants.TestIsModified) == true)

	if execMeta.isARetry {
		test.SetTag(constants.TestIsRetry, "true")

		if execMeta.isAttemptToFix {
			test.SetTag(constants.TestRetryReason, constants.AttemptToFixRetryReason)
		} else if usesEfdRetrySemantics(execMeta) {
			test.SetTag(constants.TestRetryReason, constants.EarlyFlakeDetectionRetryReason)
		} else if execMeta.isFlakyTestRetriesEnabled {
			test.SetTag(constants.TestRetryReason, constants.AutoTestRetriesRetryReason)
		} else {
			test.SetTag(constants.TestRetryReason, constants.ExternalRetryReason)
		}
	}

	if execMeta.isAttemptToFix {
		test.SetTag(constants.TestIsAttempToFix, "true")
	}

	if execMeta.isQuarantined {
		test.SetTag(constants.TestIsQuarantined, "true")
	}

	if execMeta.isDisabled {
		test.SetTag(constants.TestIsDisabled, "true")
		if !execMeta.isAttemptToFix {
			test.SetTag(constants.TestFinalStatus, constants.TestStatusSkip)
			return true
		}
	}

	return false
}

// instrumentChattyPrinter initializes the chatty printer for verbose output if logging is enabled.
func instrumentChattyPrinter(t *testing.T) {
	if !logs.IsEnabled() {
		return
	}

	chattyPrinterOnce.Do(func() {
		chatty = getTestChattyPrinter(t)
		// If the chatty printer is enabled, we wrap the writer to capture output.
		if chatty != nil && chatty.w != nil && *chatty.w != nil {
			*chatty.w = &customWriter{chatty: chatty, writer: *chatty.w}
		}
	})
}

// collectAndWriteLogs collects logs from the chatty printer and the test output, and writes them to the test.
func collectAndWriteLogs(t *testing.T, test integrations.Test, attemptOutput []byte) {
	flushOutputWriterPartial(t)

	if !logs.IsEnabled() {
		return
	}

	if chatty != nil && chatty.w != nil && *chatty.w != nil {
		if writer, ok := (*chatty.w).(*customWriter); ok {
			chattyOutput := writer.TakeOutput(test.Name())
			if len(attemptOutput) == 0 && len(chattyOutput) > 0 {
				sc := bufio.NewScanner(bytes.NewReader(chattyOutput))
				for sc.Scan() {
					test.Log(sc.Text(), "")
				}

				return
			}
		}
	}

	if attemptOutput == nil {
		if tCommon := getTestPrivateFields(t); tCommon != nil && tCommon.output != nil {
			attemptOutput = tCommon.GetOutput()
		}
	}
	if len(attemptOutput) > 0 {
		sc := bufio.NewScanner(bytes.NewReader(attemptOutput))
		for sc.Scan() {
			test.Log(sc.Text(), "")
		}
	}
}
