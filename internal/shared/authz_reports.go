package shared

// Permissions of the reports that people put together. They come on top of the permission that opens the data.
const (
	PermReportRun      = "report.run"
	PermReportShare    = "report.share"
	PermReportSchedule = "report.schedule.manage"
	PermReportSettings = "report.settings.manage"
)

// ReportScopes lists them.
func ReportScopes() []string {
	return []string{PermReportRun, PermReportShare, PermReportSchedule, PermReportSettings}
}
