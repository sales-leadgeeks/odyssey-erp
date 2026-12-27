package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

// TestALongScanKeepsNobodyWaiting: files are read one after the other, and everything else goes on meanwhile.
func TestALongScanKeepsNobodyWaiting(t *testing.T) {
	redis := asynq.RedisClientOpt{Addr: miniredis.RunT(t).Addr()}
	reading, finish, others := make(chan string, 2), make(chan struct{}), make(chan struct{}, 10)
	worker, err := NewWorker(WorkerConfig{RedisOpts: redis, TextsAtOnce: 1, Handlers: []TaskHandler{
		{Type: TaskDocumentOCR, Handler: func(_ context.Context, task *asynq.Task) error {
			reading <- string(task.Payload())
			<-finish
			return nil
		}},
		{Type: "suite:other", Handler: func(context.Context, *asynq.Task) error { others <- struct{}{}; return nil }},
	}})
	require.NoError(t, err)
	client := asynq.NewClient(redis)
	defer func() { _ = client.Close() }()
	queue := DocumentTextQueue(client)
	for _, job := range []int64{1, 1, 2} { // the second is the first once more
		require.NoError(t, queue(t.Context(), 7, job, 0))
	}
	ctx, stop := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = worker.Run(ctx) }()
	receive := func(what string, from <-chan string) string {
		t.Helper()
		select {
		case got := <-from:
			return got
		case <-time.After(20 * time.Second):
			t.Fatal(what)
			return ""
		}
	}
	require.JSONEq(t, `{"company_id":7,"job_id":1}`, receive("no file is read", reading))
	for range WorkerConcurrency + 1 {
		_, err := client.EnqueueContext(t.Context(), asynq.NewTask("suite:other", nil))
		require.NoError(t, err)
	}
	for range WorkerConcurrency + 1 {
		select {
		case <-others:
		case <-time.After(20 * time.Second):
			t.Fatal("a file that is read keeps others waiting")
		}
	}
	require.Empty(t, reading, "one at a time")
	close(finish)
	require.JSONEq(t, `{"company_id":7,"job_id":2}`, receive("the second file is not read", reading))
	stop()
	<-stopped
	require.Empty(t, reading, "each once")
}
