package telemetry

// Budget tests in telemetry_test drive the resource sampler with an in-process
// metadata client at the production sampling period.
var (
	StartTaskResourcesWith = startTaskResources
	TaskResourceInterval   = taskResourceInterval
	// The log budget counts one periodic summary per this period of task time.
	TaskResourceSummaryInterval = taskResourceSummaryInterval
)
