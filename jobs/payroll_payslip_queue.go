package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hibiken/asynq"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// EnqueuePayslip queues the mail of a payslip once a day. One that has failed for good keeps its
// id for months, and nobody would try again if it were the same every day. Two at the same time
// do no harm: whoever delivers locks the payslip.
func EnqueuePayslip(ctx context.Context, client *asynq.Client, companyID, payslipID int64) error {
	return enqueuePayslip(ctx, client, companyID, payslipID, shared.BusinessToday())
}

func enqueuePayslip(ctx context.Context, client *asynq.Client, companyID, payslipID int64, day time.Time) error {
	task, err := NewPayrollPayslipTask(companyID, payslipID)
	if err != nil {
		return err
	}
	_, err = client.EnqueueContext(ctx, task, asynq.Queue(QueueDefault), asynq.MaxRetry(5), asynq.Timeout(3*time.Minute), asynq.TaskID(fmt.Sprintf("payroll-payslip-%d-%s", payslipID, day.Format("20060102"))))
	if errors.Is(err, asynq.ErrTaskIDConflict) {
		return nil
	}
	return err
}
