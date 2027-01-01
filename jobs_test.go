package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestJobRetries(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // finish quickly without running ffmpeg or whisper
	st := newTestStore(t)
	id := seedMedia(t, st, "clip")[0].ID
	ts := httptest.NewServer(buildMux(&Config{}, st))
	defer ts.Close()
	base := ts.URL + "/api/media/" + id
	for _, job := range []struct{ start, status string }{
		{base + "/ai-tag", base + "/suggestions"},
		{base + "/subtitles", base + "/subtitles"},
		{ts.URL + "/api/ai/tag-batch", ts.URL + "/api/suggestions"},
	} {
		for attempt := 1; attempt <= 2; attempt++ {
			var result struct{ Started bool }
			if code := doJSON(t, "POST", job.start, map[string]any{"ids": []string{id}}, &result); code != 200 || !result.Started {
				t.Errorf("%s attempt %d: HTTP %d, started=%v", job.start, attempt, code, result.Started)
				break
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				var status struct{ Job *struct{ Running bool } }
				doJSON(t, "GET", job.status, nil, &status)
				if status.Job != nil && !status.Job.Running {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s did not finish", job.start)
				}
				time.Sleep(time.Millisecond)
			}
		}
	}
	if code := doJSON(t, "POST", ts.URL+"/api/jobs/batch/cancel", nil, nil); code != 404 {
		t.Errorf("completed batch still cancellable: %d", code)
	}
}

func TestConcurrentBatchCancel(t *testing.T) {
	st := newTestStore(t)
	mux := buildMux(&Config{}, st)
	post := func(path, body string) int {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return w.Code
	}
	// Hold StartJob at its DB write so cancellation overlaps startup.
	st.mu.Lock()
	started := make(chan int, 1)
	go func() { started <- post("/api/ai/tag-batch", `{"ids":["a"]}`) }()
	deadline := time.Now().Add(5 * time.Second)
	for post("/api/jobs/batch/cancel", "") != 200 {
		if time.Now().After(deadline) {
			st.mu.Unlock()
			t.Fatal("batch did not become cancellable")
		}
		time.Sleep(time.Millisecond)
	}
	st.mu.Unlock()
	if code := <-started; code != 200 {
		t.Fatalf("start: %d", code)
	}
	for {
		jobs, err := st.Jobs()
		if err != nil || len(jobs) != 1 {
			t.Fatalf("jobs: %v %v", jobs, err)
		}
		if jobs[0]["state"] == "cancelled" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cancel did not take effect: %v", jobs)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestMediaJobRejectsOverlappingRuns(t *testing.T) {
	var jobs sync.Map
	release := make(chan struct{})
	defer close(release)
	run := func() error { <-release; return nil }
	if !startMediaJob(&jobs, "clip", run) || startMediaJob(&jobs, "clip", run) {
		t.Fatal("expected exactly one start while the job is running")
	}
}
