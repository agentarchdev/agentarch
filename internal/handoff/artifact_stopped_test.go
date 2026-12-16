package handoff

import "testing"

func TestBuildArtifactParsesFollowUpStoppedMarker(t *testing.T) {
	log := "agentarch-run: result no changes were needed for the feedback\n" +
		"agentarch-run: stopped no_change\n" +
		"agentarch-run: branch agentarch/run-run-1\n"
	artifact := BuildArtifact(log, "")
	if artifact.Stopped != "no_change" {
		t.Fatalf("Stopped = %q, want no_change", artifact.Stopped)
	}
	if artifact.Answer != "no changes were needed for the feedback" {
		t.Fatalf("Answer = %q", artifact.Answer)
	}
	if BuildArtifact("agentarch-run: result done\n", "").Stopped != "" {
		t.Fatal("ordinary run parsed a stopped marker")
	}
}
