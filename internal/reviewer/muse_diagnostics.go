package reviewer

import "regexp"

// Muse 1.4.2-R4684.1 and 1.4.3-R5018.1 emit this bootstrap trace even with
// --no-session-log. 1.4.2 rotated it near 2 MiB to numbered backups (observed
// .log.1 and .log.2); 1.4.3 rotation was not observed.
// Sessions/settings and arbitrary native-reported workflow paths are excluded.
var museTraceName = regexp.MustCompile(`^(?P<source>cli-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.log)(?:\.[1-9][0-9]*)?$`)

func museDiagnostic(home string) DiagnosticSource {
	return DiagnosticSource{Root: home, Path: ".local/share/muse/local-tracing/bootstrap", Pattern: museTraceName, Stream: "muse-trace"}
}
