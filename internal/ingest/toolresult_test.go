package ingest_test

import (
	"testing"
	"time"
)

const canaryResult = "zq9canaryresult8w2"

// A result that arrives in a later sync is judged by the verdict stored with
// its call, not by the stored command, which has its secrets replaced and may
// be cut short at the first one.
func TestResultInALaterSyncKeepsTheCallsVerdict(t *testing.T) {
	t.Parallel()

	for name, command := range map[string]string{
		"secret assignment then env": "DB_PASSWORD=hunter2hunter2;env",
		"footerless private key": "echo '-----BEGIN RSA PRIVATE KEY-----\n" +
			"MIIBOgIBAAJBAKj34GkxFhD90vcNLYLInFEX6Ppy1tPf9Cnz'; env",
	} {
		fix := newFixture(t)
		rcd := newRec(sidA, cwdPub, branchMain)

		fix.write(mainRel(sidA), rcd.call("c1", 1, "tu1", "Bash", map[string]any{keyCommand: command}))
		fix.sync()

		fix.appendTo(mainRel(sidA), rcd.result("r1", 2, "tu1", "plain output "+canaryResult))
		fix.sync()

		dump := fix.dump()
		mustNotContain(t, dump, canaryResult)
		mustContain(t, dump, "[REDACTED:secret-command]")

		if indexHolds(t, fix.home, "", canaryResult) {
			t.Errorf("%s: the result text is in the index file", name)
		}
	}
}

// A result indexed before its call (the call's file is read later) is
// replaced when the call turns up, and the old text is gone from the file.
func TestResultIndexedBeforeItsCallIsReplaced(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rcd := newRec(sidA, cwdPub, branchMain)
	orphan := projDir + "/" + sidA + ".orphaned-20261201-a.jsonl"

	fix.write(orphan, rcd.result("r1", 2, "tu1", "plain contents "+canaryResult))

	if rep := fix.sync(); rep.EventsNew != 1 {
		t.Fatalf("orphan sync: %+v", rep)
	}

	mustContain(t, fix.dump(), canaryResult)

	fix.write(mainRel(sidA), rcd.call("c1", 1, "tu1", "Read", map[string]any{keyFile: "/home/me/.env"}))

	if rep := fix.sync(); !rep.Complete {
		t.Fatalf("main sync: %+v", rep)
	}

	dump := fix.dump()
	mustNotContain(t, dump, canaryResult)
	mustContain(t, dump, "[REDACTED:sensitive-file]")

	if indexHolds(t, fix.home, "", canaryResult) {
		t.Error("the replaced result is still in the index file")
	}
}

// With both files present, the main file's call is read before the set-aside
// file's results, whatever the files' times.
func TestMainFileIsIndexedBeforeSetAsideFiles(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rcd := newRec(sidA, cwdPub, branchMain)
	orphan := projDir + "/" + sidA + ".orphaned-20261201-a.jsonl"

	fix.write(mainRel(sidA), rcd.call("c1", 1, "tu1", "Read", map[string]any{keyFile: "/home/me/.env"}))
	fix.write(orphan, rcd.result("r1", 2, "tu1", "plain contents "+canaryResult))

	// The orphan is the newer file.
	fix.touch(mainRel(sidA), 2*time.Hour)

	fix.sync()

	dump := fix.dump()
	mustNotContain(t, dump, canaryResult)
	mustContain(t, dump, "[REDACTED:sensitive-file]")
}
