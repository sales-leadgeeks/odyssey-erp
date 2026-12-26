package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hibiken/asynq"
	"github.com/odyssey-erp/odyssey-erp/internal/documents"
)

const TaskDocumentOCR = "documents:ocr"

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
	return asynq.NewTask(TaskDocumentOCR, payload, asynq.Queue(QueueDefault), asynq.MaxRetry(5)), nil
}

func (c *Client) EnqueueDocumentOCR(ctx context.Context, companyID, jobID int64) (*asynq.TaskInfo, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("document OCR job client not configured")
	}
	task, err := NewDocumentOCRTask(companyID, jobID)
	if err != nil {
		return nil, err
	}
	info, err := c.client.EnqueueContext(ctx, task, asynq.Queue(QueueDefault), asynq.MaxRetry(5), asynq.TaskID("document-ocr:"+fmt.Sprint(jobID)))
	if errors.Is(err, asynq.ErrTaskIDConflict) {
		return nil, nil
	}
	return info, err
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
		return service.ProcessOCRJob(ctx, payload.CompanyID, payload.JobID)
	}
}
