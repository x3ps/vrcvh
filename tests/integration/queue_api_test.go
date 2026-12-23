package integration_test

import (
	"encoding/json"
	"testing"
	"vrcvh/internal/api"
	"vrcvh/internal/jobs"
)

func TestJobsHTTP(t *testing.T) {
	s, token := testServer(t)
	callAPI(t, s, token, "POST", "/jobs/pause", nil, 200)
	request := map[string]any{"url": "https://video.example.org/item.mp4?list=abc", "dry_run": true}
	callAPI(t, s, token, "POST", "/jobs", request, 200)
	list := func() []jobs.Job {
		w := callAPI(t, s, token, "GET", "/jobs", nil, 200)
		var page api.Page[jobs.Job]
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page.Items
	}
	if len(list()) != 0 {
		t.Error("dry run mutated queue")
	}
	request["dry_run"] = false
	for range 2 {
		callAPI(t, s, token, "POST", "/jobs", request, 200)
	}
	queue := list()
	if len(queue) != 1 || queue[0].State != "paused" {
		t.Fatal("wrong queue state")
	}
	callAPI(t, s, token, "POST", "/jobs/"+queue[0].ID+"/cancel", nil, 200)
	callAPI(t, s, token, "POST", "/jobs/resume", nil, 200)
	if list()[0].State != "cancelled" {
		t.Fatal("cancelled job revived")
	}
	temporary, token := testServer(t, `[cache]
mode="temporary"`)
	callAPI(t, temporary, token, "POST", "/jobs", request, 409)
}
