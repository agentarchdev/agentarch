package webhook

import (
	"testing"
	"time"
)

func TestDecodePullTriggerActions(t *testing.T) {
	body := []byte(`{
		"action":"opened",
		"pull_request":{
			"number":7,
			"html_url":"https://github.com/Owner/Repo/pull/7",
			"head":{"sha":"ABCDEF","ref":"feature","repo":{"full_name":"Owner/Repo"}},
			"base":{"sha":"123456","repo":{"full_name":"Owner/Repo"}}
		},
		"repository":{"full_name":"Owner/Repo"},
		"sender":{"login":"alice","type":"User"}
	}`)
	got, err := DecodePullTrigger(EventPullRequest, "d1", body, time.Unix(0, 0).UTC())
	if err != nil {
		t.Fatalf("DecodePullTrigger() unexpected error: %v", err)
	}
	if got.Action != "opened" || got.Repository != "Owner/Repo" || got.PullRequest.Number != 7 ||
		got.PullRequest.Head.SHA != "ABCDEF" {
		t.Fatalf("trigger = %+v", got)
	}
	closed := []byte(`{"action":"closed","pull_request":{"number":7},"repository":{"full_name":"Owner/Repo"}}`)
	if _, err := DecodePullTrigger(EventPullRequest, "d2", closed, time.Unix(0, 0).UTC()); err == nil {
		t.Fatal("closed action accepted, want ErrPullTriggerIgnored")
	}
}
