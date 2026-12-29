package reviewer

import "regexp"

// Muse emits this bootstrap trace independently of session logging (observed
// on 1.4.2-R4684.1 and 1.4.3-R5018.1 while MAR passed --no-session-log). 1.4.2
// rotated it near 2 MiB to numbered backups (observed .log.1 and .log.2); 1.4.3
// rotation was not observed. Session logs are collected separately below;
// settings and arbitrary native-reported workflow paths are excluded.
var museTraceName = regexp.MustCompile(`^(?P<source>cli-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.log)(?:\.[1-9][0-9]*)?$`)

func museDiagnostic(home string) DiagnosticSource {
	return DiagnosticSource{Root: home, Path: ".local/share/muse/local-tracing/bootstrap", Pattern: museTraceName, Stream: "muse-trace"}
}

// Discover only native session.jsonl files in a fresh invocation home. Reuse
// pinned directory descriptors, symlink rejection, byte/file/entry budgets,
// record screening and final draining from the ordinary diagnostic collector.
// Native-reported paths never become filesystem inputs.
func (c *evidenceCapture) followMuseSessions(home string) func() {
	return c.followSessions(home, ".local/share/muse/sessions", Muse)
}
