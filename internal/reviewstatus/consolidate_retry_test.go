package reviewstatus

import "testing"

func TestConsolidationRetryProbeBindsAggregateBeforeAnyModelStarted(t *testing.T) {
	testAggregateRetryProbe(t, "normalize")
}

func TestConsolidationGuardedRecoveryProgress(t *testing.T) {
	testGuardedRecoveryProgress(t, "Normalize", "Consolidate")
}
