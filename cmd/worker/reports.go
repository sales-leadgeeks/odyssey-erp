package main

import (
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/reporting"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// newReportSender makes and sends the reports of timetables. It reads what people may do as the pages do.
func newReportSender(pool *pgxpool.Pool, cfg *app.Config, notices *notifications.Dispatcher, inbox *notifications.Service, mail *shared.MailClient, files *connectors.Service, logger *slog.Logger) *reporting.Sender {
	return &reporting.Sender{Pool: pool, Reader: reporting.NewReader(pool), Rights: app.ReportRights(rbac.NewService(rbac.NewRepository(pool)), cfg.ReleaseProfile), Notices: notices, Inbox: inbox, Mail: mail, Files: files, BaseURL: cfg.AppBaseURL, Actor: cfg.WorkerSystemUserID, Logger: logger}
}
