package queue

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/deckhouse/deckhouse/pkg/log"
	ms "github.com/deckhouse/deckhouse/pkg/metrics-storage"
	"github.com/flant/shell-operator/pkg/task"
)

func newWaitQueue(ctx context.Context) *TaskQueue {
	return NewTasksQueue("wake", ms.NewMetricStorage(ms.WithNewRegistry(), ms.WithLogger(log.NewNop())), WithContext(ctx))
}

func TestWakeEmptyQueue(t *testing.T) {
	t.Setenv("QUEUE_ACTIONS_METRICS", "no")
	for _, tc := range []struct {
		name string
		add  func(*TaskQueue, ...task.Task)
	}{
		{"first", (*TaskQueue).AddFirst}, {"last", (*TaskQueue).AddLast},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := newWaitQueue(t.Context())
				defer q.Stop()
				result := make(chan task.Task, 1)
				go func() { result <- q.waitForTask(0) }()
				synctest.Wait()
				time.Sleep(3 * time.Second)
				if s := q.GetStatus(); s != "waiting for task 3s" {
					t.Fatalf("status: %s", s)
				}
				want := &task.BaseTask{Id: "head"}
				tc.add(q, want)
				synctest.Wait()
				select {
				case got := <-result:
					if got != want {
						t.Fatal("wrong head")
					}
				default:
					t.Fatal("enqueue did not wake the worker")
				}
			})
		})
	}
}

func TestQueueRetryWait(t *testing.T) {
	t.Setenv("QUEUE_ACTIONS_METRICS", "no")
	synctest.Test(t, func(t *testing.T) {
		q := newWaitQueue(t.Context())
		defer q.Stop()
		q.AddLast(&task.BaseTask{Id: "retry"})
		result := make(chan task.Task, 1)
		go func() { result <- q.waitForTask(time.Hour) }()
		synctest.Wait()
		want := &task.BaseTask{Id: "first"}
		q.AddFirst(want)
		synctest.Wait()
		if len(result) != 0 {
			t.Fatal("enqueue skipped retry delay")
		}
		q.CancelTaskDelay()
		q.CancelTaskDelay()
		synctest.Wait()
		if len(result) != 1 || <-result != want {
			t.Fatal("cancellation did not return current head")
		}
		start := time.Now()
		if q.waitForTask(time.Second) != want || time.Since(start) != time.Second {
			t.Fatal("next retry lost its delay")
		}
		q.RemoveFirst()
		q.RemoveFirst()
		go func() { result <- q.waitForTask(0) }()
		synctest.Wait()
		if len(result) != 0 {
			t.Fatal("stale notification returned an empty head")
		}
		q.Stop()
		if <-result != nil {
			t.Fatal("stop should interrupt idle wait")
		}
	})
}
