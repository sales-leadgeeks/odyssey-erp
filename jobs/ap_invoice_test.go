package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

// Stand-ins for ap.ErrInvoiceNotFound / ap.ErrActorMismatch; jobs cannot
// import internal/ap (import cycle), so the worker passes the real sentinels.
var (
	errTestInvoiceNotFound = errors.New("invoice not found")
	errTestActorMismatch   = errors.New("ap: task actor does not match invoice creator")
	errTestBusy            = errors.New("ap: invoice processing is held by another session")
)

type apProcessFake struct {
	mu    sync.Mutex
	err   error
	seq   []error // consumed one per call before falling back to err
	calls int
}

func (f *apProcessFake) Process(context.Context, int64, int64, int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if len(f.seq) > 0 {
		next := f.seq[0]
		f.seq = f.seq[1:]
		return next
	}
	return f.err
}

func (f *apProcessFake) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func apInvoiceTask(t *testing.T, invoiceID, createdBy int64) *asynq.Task {
	t.Helper()
	payload, err := json.Marshal(ProcessAPInvoicePayload{CompanyID: 3, InvoiceID: invoiceID, CreatedBy: createdBy})
	require.NoError(t, err)
	return asynq.NewTask(TaskProcessAPInvoice, payload)
}

func TestHandleProcessAPInvoiceErrorMapping(t *testing.T) {
	transient := errors.New("db down")
	tests := []struct {
		name      string
		task      func(t *testing.T) *asynq.Task
		err       error
		wantErr   error
		wantSkip  bool
		wantNoErr bool
		wantCalls int
	}{
		{name: "processed", task: func(t *testing.T) *asynq.Task { return apInvoiceTask(t, 5, 1) }, wantNoErr: true, wantCalls: 1},
		{name: "malformed payload skips retry", task: func(*testing.T) *asynq.Task { return asynq.NewTask(TaskProcessAPInvoice, []byte("{")) }, wantSkip: true},
		{name: "zero invoice id skips retry", task: func(t *testing.T) *asynq.Task { return apInvoiceTask(t, 0, 1) }, wantSkip: true},
		{name: "negative invoice id skips retry", task: func(t *testing.T) *asynq.Task { return apInvoiceTask(t, -3, 1) }, wantSkip: true},
		{name: "not found skips retry", task: func(t *testing.T) *asynq.Task { return apInvoiceTask(t, 5, 1) }, err: fmt.Errorf("%w: id 5", errTestInvoiceNotFound), wantErr: errTestInvoiceNotFound, wantSkip: true, wantCalls: 1},
		{name: "actor mismatch skips retry", task: func(t *testing.T) *asynq.Task { return apInvoiceTask(t, 5, 999) }, err: fmt.Errorf("%w: invoice 5", errTestActorMismatch), wantErr: errTestActorMismatch, wantSkip: true, wantCalls: 1},
		{name: "busy lock is retryable, not skipped", task: func(t *testing.T) *asynq.Task { return apInvoiceTask(t, 5, 1) }, err: fmt.Errorf("%w: invoice 5", errTestBusy), wantErr: errTestBusy, wantCalls: 1},
		{name: "transient error retries", task: func(t *testing.T) *asynq.Task { return apInvoiceTask(t, 5, 1) }, err: transient, wantErr: transient, wantCalls: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := &apProcessFake{err: tc.err}
			err := HandleProcessAPInvoice(fake.Process, errTestInvoiceNotFound, errTestActorMismatch)(context.Background(), tc.task(t))
			require.Equal(t, tc.wantCalls, fake.Calls())
			if tc.wantNoErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
			require.Equal(t, tc.wantSkip, errors.Is(err, asynq.SkipRetry))
		})
	}
}

func TestEnqueueProcessAPInvoiceUsesStableTaskID(t *testing.T) {
	mr := miniredis.RunT(t)
	redisOpts := asynq.RedisClientOpt{Addr: mr.Addr()}
	client := asynq.NewClient(redisOpts)
	t.Cleanup(func() { _ = client.Close() })

	require.NoError(t, EnqueueProcessAPInvoice(client, 3, 42, 7))
	require.NoError(t, EnqueueProcessAPInvoice(client, 3, 42, 7), "duplicate enqueue must collapse to nil")

	inspector := asynq.NewInspector(redisOpts)
	t.Cleanup(func() { _ = inspector.Close() })
	info, err := inspector.GetTaskInfo(QueueDefault, APInvoiceProcessTaskID(42))
	require.NoError(t, err)
	require.Equal(t, "ap-invoice-process:42", info.ID)
	require.Equal(t, APInvoiceProcessMaxRetry, info.MaxRetry)
	require.Equal(t, 5, info.MaxRetry, "retry budget is sized to outlast the orphaned-lock bound; see APInvoiceProcessMaxRetry")
	require.Equal(t, APInvoiceProcessTimeout, info.Timeout)
	require.Equal(t, 5*time.Minute, info.Timeout)
	pending, err := inspector.ListPendingTasks(QueueDefault)
	require.NoError(t, err)
	require.Len(t, pending, 1)
}

func TestWorkerArchivesForgedAPActorWithoutRetry(t *testing.T) {
	mr := miniredis.RunT(t)
	redisOpts := asynq.RedisClientOpt{Addr: mr.Addr()}
	fake := &apProcessFake{err: fmt.Errorf("%w: invoice 9", errTestActorMismatch)}
	worker, err := NewWorker(WorkerConfig{
		RedisOpts:      redisOpts,
		Mailer:         &mailFake{},
		RetryDelayFunc: func(int, error, *asynq.Task) time.Duration { return 10 * time.Millisecond },
		Handlers: []TaskHandler{{
			Type:    TaskProcessAPInvoice,
			Handler: HandleProcessAPInvoice(fake.Process, errTestInvoiceNotFound, errTestActorMismatch),
		}},
	})
	require.NoError(t, err)

	client := asynq.NewClient(redisOpts)
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- worker.Run(ctx) }()

	require.NoError(t, EnqueueProcessAPInvoice(client, 3, 9, 999))

	inspector := asynq.NewInspector(redisOpts)
	t.Cleanup(func() { _ = inspector.Close() })
	var info *asynq.TaskInfo
	require.Eventually(t, func() bool {
		info, err = inspector.GetTaskInfo(QueueDefault, APInvoiceProcessTaskID(9))
		return err == nil && info.State == asynq.TaskStateArchived
	}, 15*time.Second, 50*time.Millisecond)
	require.Equal(t, 0, info.Retried)
	require.Contains(t, info.LastErr, errTestActorMismatch.Error())
	require.Equal(t, 1, fake.Calls())

	cancel()
	select {
	case <-errCh:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop")
	}
}

// runAPWorker starts an asynq server wired like the worker's ap:invoice_process
// handler, with a 10ms retry delay and a 50ms retry-forwarder interval (the
// asynq default of 5s per retry would make multi-retry tests slow), and
// enqueues the invoice through EnqueueProcessAPInvoice so the production
// MaxRetry and timeout apply. The server is shut down at test cleanup.
func runAPWorker(t *testing.T, fake *apProcessFake, invoiceID int64) *asynq.Inspector {
	t.Helper()
	mr := miniredis.RunT(t)
	redisOpts := asynq.RedisClientOpt{Addr: mr.Addr()}
	srv := asynq.NewServer(redisOpts, asynq.Config{
		Concurrency:              1,
		DelayedTaskCheckInterval: 50 * time.Millisecond,
		RetryDelayFunc:           func(int, error, *asynq.Task) time.Duration { return 10 * time.Millisecond },
		Queues:                   map[string]int{QueueDefault: 1},
	})
	mux := asynq.NewServeMux()
	mux.HandleFunc(TaskProcessAPInvoice, HandleProcessAPInvoice(fake.Process, errTestInvoiceNotFound, errTestActorMismatch))
	require.NoError(t, srv.Start(mux))
	t.Cleanup(srv.Shutdown)

	client := asynq.NewClient(redisOpts)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, EnqueueProcessAPInvoice(client, 3, invoiceID, 1))

	inspector := asynq.NewInspector(redisOpts)
	t.Cleanup(func() { _ = inspector.Close() })
	return inspector
}

func TestWorkerRetriesBusyAPInvoiceUntilHolderFinishes(t *testing.T) {
	busy := fmt.Errorf("%w: invoice 11", errTestBusy)
	fake := &apProcessFake{seq: []error{busy, busy, busy}}
	inspector := runAPWorker(t, fake, 11)

	// A completed task is deleted (no retention), so the task disappears from
	// the inspector once the fourth delivery returned nil.
	require.Eventually(t, func() bool {
		_, err := inspector.GetTaskInfo(QueueDefault, APInvoiceProcessTaskID(11))
		return errors.Is(err, asynq.ErrTaskNotFound)
	}, 15*time.Second, 20*time.Millisecond)
	require.Equal(t, 4, fake.Calls(), "three busy deliveries are retried, the fourth converges")
	archived, err := inspector.ListArchivedTasks(QueueDefault)
	require.NoError(t, err)
	require.Empty(t, archived, "a busy lock that clears must not archive the task")
}

func TestWorkerArchivesAPInvoiceWhenBusyLockNeverClears(t *testing.T) {
	busy := fmt.Errorf("%w: invoice 12", errTestBusy)
	fake := &apProcessFake{err: busy}
	inspector := runAPWorker(t, fake, 12)

	var info *asynq.TaskInfo
	var err error
	require.Eventually(t, func() bool {
		info, err = inspector.GetTaskInfo(QueueDefault, APInvoiceProcessTaskID(12))
		return err == nil && info.State == asynq.TaskStateArchived
	}, 15*time.Second, 20*time.Millisecond)
	require.Equal(t, APInvoiceProcessMaxRetry, info.Retried, "every retry is used before archiving")
	require.Equal(t, APInvoiceProcessMaxRetry+1, fake.Calls())
	require.Contains(t, info.LastErr, errTestBusy.Error(), "the archive must show why the task failed")
}

func TestEnqueueProcessAPInvoiceFailsClosedBeforeQueueUse(t *testing.T) {
	tests := []struct {
		name        string
		client      *asynq.Client
		companyID   int64
		invoiceID   int64
		createdBy   int64
		wantMessage string
	}{
		{name: "queue client", companyID: 3, invoiceID: 7, createdBy: 11, wantMessage: "queue client"},
		{name: "company", client: &asynq.Client{}, invoiceID: 7, createdBy: 11, wantMessage: "company"},
		{name: "invoice id", client: &asynq.Client{}, companyID: 3, createdBy: 11, wantMessage: "invoice id"},
		{name: "creator", client: &asynq.Client{}, companyID: 3, invoiceID: 7, wantMessage: "creator"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := EnqueueProcessAPInvoice(tt.client, tt.companyID, tt.invoiceID, tt.createdBy)
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.wantMessage)
		})
	}
}

func TestEnqueueProcessAPInvoiceDeduplicatesByInvoiceID(t *testing.T) {
	redis := miniredis.RunT(t)
	redisOpts := asynq.RedisClientOpt{Addr: redis.Addr()}
	client := asynq.NewClient(redisOpts)
	t.Cleanup(func() { _ = client.Close() })

	require.NoError(t, EnqueueProcessAPInvoice(client, 3, 7, 11))
	require.NoError(t, EnqueueProcessAPInvoice(client, 3, 7, 12))

	inspector := asynq.NewInspector(redisOpts)
	t.Cleanup(func() { _ = inspector.Close() })
	tasks, err := inspector.ListPendingTasks(QueueDefault)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.Equal(t, APInvoiceProcessTaskID(7), tasks[0].ID)
	require.Equal(t, TaskProcessAPInvoice, tasks[0].Type)
}

func TestHandleProcessAPInvoiceRejectsUnconfiguredOrInvalidTasks(t *testing.T) {
	processor := func(context.Context, int64, int64, int64) error { return nil }
	tests := []struct {
		name string
		fn   func(context.Context, int64, int64, int64) error
		task *asynq.Task
	}{
		{name: "processor", task: asynq.NewTask(TaskProcessAPInvoice, []byte(`{"invoice_id":7,"created_by":11}`))},
		{name: "task", fn: processor},
		{name: "malformed payload", fn: processor, task: asynq.NewTask(TaskProcessAPInvoice, []byte("{"))},
		{name: "missing invoice", fn: processor, task: asynq.NewTask(TaskProcessAPInvoice, []byte(`{"created_by":11}`))},
		{name: "missing creator", fn: processor, task: asynq.NewTask(TaskProcessAPInvoice, []byte(`{"invoice_id":7}`))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := HandleProcessAPInvoice(tt.fn)(context.Background(), tt.task)
			require.Error(t, err)
			require.True(t, errors.Is(err, asynq.SkipRetry), "error = %v", err)
		})
	}
}

func TestHandleProcessAPInvoicePassesValidatedPayload(t *testing.T) {
	var got [3]int64
	processor := func(_ context.Context, companyID, invoiceID, createdBy int64) error {
		got = [3]int64{companyID, invoiceID, createdBy}
		return nil
	}
	for payload, want := range map[string][3]int64{
		`{"company_id":3,"invoice_id":7,"created_by":11}`: {3, 7, 11},
		`{"invoice_id":7,"created_by":11}`:                {0, 7, 11}, // queued by an earlier release
	} {
		require.NoError(t, HandleProcessAPInvoice(processor)(context.Background(), asynq.NewTask(TaskProcessAPInvoice, []byte(payload))))
		require.Equal(t, want, got)
	}
}
