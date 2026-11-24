package telemetry

// Budget tests in telemetry_test drive the resource sampler with an in-process
// metadata client at the production sampling period.
var (
	StartTaskResourcesWith = startTaskResources
	TaskResourceInterval   = taskResourceInterval
)
