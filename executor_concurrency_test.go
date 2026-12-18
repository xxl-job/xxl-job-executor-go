package xxl

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestOverlappingRuns(t *testing.T) {
	for _, tc := range []struct {
		name      string
		secondJob int64
		strategy  string
		killFirst bool
	}{
		{"shared handler", 697, discardLater, false},
		{"cover earlier run", 696, coverEarly, false},
		{"restart after kill", 696, discardLater, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			callbacks := make(chan call, 3)
			admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var result call
				if err := json.NewDecoder(r.Body).Decode(&result); err != nil {
					t.Error(err)
				}
				callbacks <- result
			}))
			defer admin.Close()

			// 只模拟调度和回调，避免 Init 启动常驻的注册协程。
			e := newExecutor(ServerAddr(admin.URL))
			e.log = e.opts.l
			e.regList = &taskList{data: make(map[string]*Task)}
			e.runList = &taskList{data: make(map[string]*Task)}
			started := make(chan context.Context, 2)
			release := []chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
			stop := make(chan struct{})
			defer close(stop)
			e.RegTask("dispatch", func(ctx context.Context, req *RunReq) string {
				started <- ctx
				// 模拟已收到取消信号、但仍在收尾的旧任务。
				select {
				case <-release[req.LogID-1]:
				case <-stop:
				}
				return Int64ToStr(req.JobID)
			})

			run := func(jobID, logID int64, strategy string) *httptest.ResponseRecorder {
				t.Helper()
				body, err := json.Marshal(RunReq{
					JobID: jobID, LogID: logID, ExecutorHandler: "dispatch",
					ExecutorBlockStrategy: strategy,
				})
				if err != nil {
					t.Fatal(err)
				}
				w := httptest.NewRecorder()
				e.RunTask(w, httptest.NewRequest("POST", "/run", bytes.NewReader(body)))
				return w
			}
			start := func(jobID, logID int64, strategy string) context.Context {
				t.Helper()
				w := run(jobID, logID, strategy)
				if !bytes.Equal(w.Body.Bytes(), returnGeneral()) {
					t.Fatalf("job %d rejected: %s", jobID, w.Body)
				}
				select {
				case ctx := <-started:
					return ctx
				case <-time.After(5 * time.Second):
					t.Fatal("handler did not start")
					return nil
				}
			}
			finish := func(jobID, logID int64) {
				t.Helper()
				close(release[logID-1])
				select {
				case result := <-callbacks:
					if len(result) != 1 || result[0].LogID != logID || result[0].HandleMsg != Int64ToStr(jobID) {
						body, _ := json.Marshal(result)
						t.Errorf("unexpected callback for job %d log %d: %s", jobID, logID, body)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("missing callback")
				}
			}

			first := start(696, 1, discardLater)
			if tc.killFirst {
				w := httptest.NewRecorder()
				e.KillTask(w, httptest.NewRequest("POST", "/kill", bytes.NewBufferString(`{"jobId":696}`)))
				if !bytes.Equal(w.Body.Bytes(), returnGeneral()) {
					t.Fatalf("kill failed: %s", w.Body)
				}
			}
			second := start(tc.secondJob, 2, tc.strategy)
			if (first.Err() != nil) != (tc.secondJob == 696) || second.Err() != nil {
				t.Fatalf("unexpected cancellation: first=%v second=%v", first.Err(), second.Err())
			}
			finish(696, 1)
			// 旧回调到达后，新任务仍应阻止同一 Job 重入。
			var rejected call
			w := run(tc.secondJob, 3, discardLater)
			if err := json.Unmarshal(w.Body.Bytes(), &rejected); err != nil || len(rejected) != 1 || rejected[0].HandleCode != FailureCode {
				t.Fatalf("expected duplicate rejection, got %s", w.Body)
			}
			finish(tc.secondJob, 2)
			select {
			case <-second.Done():
			case <-time.After(5 * time.Second):
				t.Error("completed run did not release its context")
			}
			if e.runList.Exists("696") || e.runList.Exists("697") {
				t.Error("finished job still marked running")
			}
		})
	}
}
