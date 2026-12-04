package ingest_test

import (
	"os"
	"testing"
	"time"
)

const agentRel = projDir + "/" + sidA + "/subagents/agent-g1.jsonl"

// orderSet is one root session spread over files whose records overlap and
// disagree about cwd, branch, title and parent, plus an unrelated session.
type orderSet struct {
	main, aside, agent, other []string
	meta                      string
}

func buildOrderSet() orderSet {
	mainRec := newRec(sidA, cwdPub, "b-main")
	subRec := newRec(sidA, cwdPub+"/sub", "b-main")
	asideRec := newRec(sidA, "/work/early", "b-early")
	agentRec := newRec(sidA, cwdPub, "b-agent")
	otherRec := newRec(sidB, "/work/other", branchMain)

	return orderSet{
		main: []string{
			mainRec.prompt("u1", 10, "main prompt"),
			mainRec.reply("u2", 11, "main reply"),
			mainRec.call("c1", 12, "tu1", "Read", map[string]any{keyFile: "/work/pub/a.go"}),
			mainRec.result("r1", 13, "tu1", "package a"),
			`{"type":"pr-link","prUrl":"https://github.com/x/y/pull/1"}`,
			`{"type":"derived-from","sessionId":"` + sidA + `","sessions":[{"id":"parent-main"}]}`,
			title(sidA, "main title"),
			subRec.prompt("u5", 20, "later prompt"),
			title(sidA, "main title, final"),
		},
		aside: []string{
			asideRec.prompt("u0", 5, "early prompt"),
			asideRec.prompt("u1", 10, "main prompt"),
			asideRec.reply("u2", 11, "main reply"),
			`{"type":"derived-from","sessionId":"` + sidA + `","sessions":[{"id":"parent-aside"}]}`,
			title(sidA, "aside title"),
		},
		agent: []string{agentRec.prompt("s1", 12, "agent work"), agentRec.reply("s2", 13, "agent done")},
		meta:  `{"agentType":"reviewer","description":"Review it","toolUseId":"toolu_g1"}`,
		other: []string{otherRec.prompt("o1", 30, "unrelated")},
	}
}

// touch sets the file's mtime, which decides the processing order.
func (f *fixture) touch(rel string, age time.Duration) {
	f.t.Helper()

	mtime := f.now.Add(-time.Hour - age)

	err := os.Chtimes(f.path(rel), mtime, mtime)
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) writeSet(set orderSet) {
	f.write(mainRel(sidA), set.main...)
	f.write(mainRel(sidA)+".superseded-1", set.aside...)
	f.write(agentRel, set.agent...)
	f.write(agentRel[:len(agentRel)-len(".jsonl")]+".meta.json", set.meta)
	f.write(mainRel(sidB), set.other...)
}

// TestIndexIsIndependentOfProcessingOrder is invariant 3: whatever order the
// files are read in, and wherever the increments split them, the index is the
// same.
func TestIndexIsIndependentOfProcessingOrder(t *testing.T) {
	t.Parallel()

	set := buildOrderSet()

	base := newFixture(t)
	base.writeSet(set)
	base.touch(mainRel(sidA), 0)
	base.sync()

	want := base.dump()

	// Spot-check the rules the dump has to satisfy.
	mustContain(t, want,
		"|main title, final|", // last title of the main file, not the set-aside copy's
		"|parent-main|",       // the main file's derived-from
		"|/work/early|",       // the earliest cwd of any file
		"|b-early|",
		"https://github.com/x/y/pull/1",
		"g1|"+sidA+"|subagent")
	mustNotContain(t, want, "aside title", "parent-aside")

	for name, run := range orderVariants(set) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fix := newFixture(t)
			run(fix)

			if got := fix.dump(); got != want {
				t.Errorf("index differs from the single-pass one:\n--- got\n%s\n--- want\n%s", got, want)
			}
		})
	}
}

// orderVariants are the ways to feed the same files to a fresh index: in a
// different file order, and split into increments at different points.
func orderVariants(set orderSet) map[string]func(*fixture) {
	return map[string]func(*fixture){
		"set-aside first": func(fix *fixture) {
			fix.writeSet(set)
			fix.touch(mainRel(sidA)+".superseded-1", 0)
			fix.touch(mainRel(sidA), 5*time.Minute)
			fix.touch(agentRel, 10*time.Minute)
			fix.sync()
		},
		"subagent first": func(fix *fixture) {
			fix.writeSet(set)
			fix.touch(agentRel, 0)
			fix.touch(mainRel(sidB), time.Minute)
			fix.touch(mainRel(sidA)+".superseded-1", 2*time.Minute)
			fix.touch(mainRel(sidA), 3*time.Minute)
			fix.sync()
		},
		"increments, main last": func(fix *fixture) {
			fix.write(mainRel(sidA)+".superseded-1", set.aside...)
			fix.sync()
			fix.write(agentRel, set.agent[:1]...)
			fix.write(agentRel[:len(agentRel)-len(".jsonl")]+".meta.json", set.meta)
			fix.sync()
			fix.appendTo(agentRel, set.agent[1:]...)
			fix.write(mainRel(sidB), set.other...)
			fix.sync()

			for idx := range set.main {
				fix.appendTo(mainRel(sidA), set.main[idx])
				fix.sync()
			}
		},
		"increments, main first": func(fix *fixture) {
			fix.write(mainRel(sidA), set.main[:3]...)
			fix.sync()
			fix.appendTo(mainRel(sidA), set.main[3:6]...)
			fix.write(mainRel(sidA)+".superseded-1", set.aside...)
			fix.sync()
			fix.appendTo(mainRel(sidA), set.main[6:]...)
			fix.write(agentRel, set.agent...)
			fix.write(agentRel[:len(agentRel)-len(".jsonl")]+".meta.json", set.meta)
			fix.write(mainRel(sidB), set.other...)
			fix.sync()
		},
	}
}
