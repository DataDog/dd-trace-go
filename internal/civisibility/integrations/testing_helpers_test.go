// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package integrations

import (
	"sync"

	"github.com/DataDog/dd-trace-go/v2/internal/bazel"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/utils"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/utils/net"
	internaltelemetry "github.com/DataDog/dd-trace-go/v2/internal/telemetry"
)

func resetCIVisibilityStateForTesting() {
	stopCIVisibilitySignalHandler()

	additionalFeaturesResetting.Store(true)
	additionalFeaturesInitializationMu.Lock()
	defer func() {
		additionalFeaturesResetting.Store(false)
		additionalFeaturesInitializationMu.Unlock()
	}()

	internaltelemetry.StopApp()

	settingsInitializationOnce = sync.Once{}
	additionalFeaturesInitializationOnce = sync.Once{}
	additionalFeaturesInitialized.Store(false)

	closeActions = nil
	preCloseActions = nil
	ciVisibilityShutdownDone = nil

	ciVisibilityClient = nil
	ciVisibilitySettings = net.SettingsResponseData{}
	ciVisibilityBackendSlowTestRetries = [4]int{}
	ciVisibilityKnownTests = net.KnownTestsResponseData{}
	ciVisibilityFlakyRetriesSettings = FlakyRetriesSetting{}
	ciVisibilitySkippables = nil
	ciVisibilitySkippablesResponse = nil
	ciVisibilityTestManagementTests = net.TestManagementTestsResponseDataModules{}
	ciVisibilityImpactedTestsAnalyzer = nil
	sourceFileMetadataCache = sync.Map{}
	sourceFunctionMetadataCache = sync.Map{}

	repositoryUploadHooksMu.Lock()
	uploadRepositoryChangesFunc = nil
	getSearchCommitsFunc = func() (*searchCommitsResponse, error) {
		return newSearchCommitsResponse(nil, nil, false), nil
	}
	unshallowGitRepositoryFunc = utils.UnshallowGitRepository
	sendObjectsPackFileFunc = sendObjectsPackFile
	repositoryUploadHooksMu.Unlock()

	newCIVisibilityClientWithServiceNameFunc = net.NewClientWithServiceName

	utils.ResetCITags()
	utils.ResetCIMetrics()
	utils.ResetCodeOwnersForTesting()
	bazel.ResetForTesting()
}
