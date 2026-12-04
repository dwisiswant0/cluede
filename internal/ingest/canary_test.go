package ingest_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"go.dw1.io/cluede/internal/redact"            //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/redact/redacttest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// canaryLines turns every canary into transcript records shaped the way its
// Context needs: a Bash command, or a file_path, on a tool_use, and for a
// result the matching tool_result.
func canaryLines(rcd rec, canaries []redacttest.Canary) ([]string, []string) {
	var calls, results []string

	for idx, canary := range canaries {
		uuid, toolID := fmt.Sprintf("c%d", idx), fmt.Sprintf("tu%d", idx)
		sec := 100 + 2*idx

		switch canary.Context.Kind {
		case redact.KindToolCall:
			calls = append(calls, rcd.call(uuid, sec, toolID, canary.Context.Tool, canaryInput(canary, canary.Text)))
		case redact.KindToolResult:
			calls = append(calls, rcd.call(uuid, sec, toolID, canary.Context.Tool, canaryInput(canary, "")))
			results = append(results, rcd.result("r"+uuid, sec+1, toolID, canary.Text))
		default:
			calls = append(calls, rcd.reply(uuid, sec, canary.Text))
		}
	}

	return calls, results
}

func canaryInput(canary redacttest.Canary, content string) map[string]any {
	if canary.Context.Command != "" {
		return map[string]any{keyCommand: canary.Context.Command}
	}

	input := map[string]any{keyFile: canary.Context.Path}
	if content != "" {
		input["content"] = content
	}

	return input
}

func TestCanariesNeverReachTheIndexButStayInTheArchive(t *testing.T) {
	t.Parallel()

	for name, split := range map[string]bool{"one increment": false, "result in a later increment": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fix := newFixture(t)
			canaries := redacttest.Canaries("ingest-" + name)
			calls, results := canaryLines(newRec(sidA, cwdPub, branchMain), canaries)

			if split {
				fix.write(mainRel(sidA), calls...)
				fix.sync()
				fix.appendTo(mainRel(sidA), results...)
			} else {
				fix.write(mainRel(sidA), append(calls, results...)...)
			}

			total := fix.sync()
			if len(total.Redactions) == 0 {
				t.Fatal("nothing was redacted")
			}

			archived := archiveText(t, fix.home)

			for _, canary := range canaries {
				if rawContains(t, fix.home, canary.Secret) {
					t.Errorf("%s: secret %q is in an index file", canary.Name, canary.Secret)
				}

				if !strings.Contains(archived, canary.Secret) {
					t.Errorf("%s: secret missing from the archive", canary.Name)
				}
			}
		})
	}
}

func TestPurgeLeavesNoCanaryAnywhere(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	canaries := redacttest.Canaries("purge")
	calls, results := canaryLines(newRec(sidA, cwdPub, branchMain), canaries)

	fix.write(mainRel(sidA), append(calls, results...)...)
	agent := newRec(sidA, cwdPub, branchMain)
	fix.write(projDir+"/"+sidA+"/subagents/agent-p1.jsonl", agent.reply("s1", 5, canaries[0].Text))
	fix.sync()

	for _, canary := range canaries {
		if !homeContains(t, fix.home, canary.Secret) {
			t.Fatalf("setup: %s is not in the archive", canary.Name)
		}
	}

	rep, err := fix.syn.Purge(context.Background(), []string{sidA})
	if err != nil {
		t.Fatal(err)
	}

	if len(rep.Sessions) != 2 {
		t.Errorf("purged sessions: %+v", rep.Sessions)
	}

	for _, canary := range canaries {
		if homeContains(t, fix.home, canary.Secret) {
			t.Errorf("%s: secret still under the home after purge", canary.Name)
		}
	}
}
