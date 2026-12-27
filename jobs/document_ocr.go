package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hibiken/asynq"
	"github.com/odyssey-erp/odyssey-erp/internal/documents"
)

const (
	TaskDocumentOCR = "documents:ocr"
	// TaskDocumentTextSweep takes up readings of files that were lost. It is not registered for v0.10-core, where no
	// file is read.
	TaskDocumentTextSweep = "documents:text_sweep"
	// QueueDocumentText has a server of its own in the worker: a long scan does not keep emails waiting.
	QueueDocumentText = "document-text"
)

type DocumentOCRPayload struct {
	CompanyID int64 `json:"company_id,omitempty"` // 0 in tasks of a release that did not name it
	JobID     int64 `json:"job_id"`
}

func NewDocumentOCRTask(companyID, jobID int64) (*asynq.Task, error) {
	if companyID <= 0 || jobID <= 0 {
		return nil, errors.New("document OCR company and job id required")
	}
	payload, err := json.Marshal(DocumentOCRPayload{CompanyID: companyID, JobID: jobID})
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(TaskDocumentOCR, payload, asynq.Queue(QueueDocumentText), asynq.MaxRetry(5)), nil
}

// DocumentTextQueue queues the reading of files. attempt is how often one was begun: a second task for the same attempt is
// not queued.
func DocumentTextQueue(client *asynq.Client) func(ctx context.Context, companyID, jobID int64, attempt int) error {
	return func(ctx context.Context, companyID, jobID int64, attempt int) error {
		task, err := NewDocumentOCRTask(companyID, jobID)
		if err != nil {
			return err
		}
		if _, err = client.EnqueueContext(ctx, task, asynq.TaskID(fmt.Sprintf("document-ocr:%d:%d", jobID, attempt))); errors.Is(err, asynq.ErrTaskIDConflict) {
			return nil
		}
		return err
	}
}

func HandleDocumentOCR(service *documents.Service) asynq.HandlerFunc {
	return func(ctx context.Context, task *asynq.Task) error {
		if service == nil {
			return fmt.Errorf("document OCR service not configured: %w", asynq.SkipRetry)
		}
		var payload DocumentOCRPayload
		if err := json.Unmarshal(task.Payload(), &payload); err != nil || payload.JobID <= 0 {
			return fmt.Errorf("invalid document OCR task: %w", asynq.SkipRetry)
		}
		if payload.CompanyID <= 0 {
			companyID, err := service.CompanyOfOCRJob(ctx, payload.JobID)
			if err != nil {
				return err
			}
			payload.CompanyID = companyID
		}
		retried, _ := asynq.GetRetryCount(ctx)
		most, _ := asynq.GetMaxRetry(ctx)
		err := service.ProcessOCRJob(ctx, payload.CompanyID, payload.JobID, retried >= most)
		if errors.Is(err, documents.ErrForeignOCRJob) {
			return fmt.Errorf("%w: %w", err, asynq.SkipRetry)
		}
		return err
	}
}

// HandleDocumentTextSweep queues readings that nobody has touched for longer than one takes, and tidies up after workers
// that were killed.
func HandleDocumentTextSweep(service *documents.Service, longest time.Duration, tidy func() error) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error {
		return errors.Join(tidy(), service.ResumeReadings(ctx, longest+5*time.Minute))
	}
}
