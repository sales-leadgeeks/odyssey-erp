# Odyssey ERP Handler Guidelines

These guidelines standardize server-rendered HTTP handlers in Odyssey.

## 1. Structure and Flow

1. **Authentication & Authorization**
   - Mount handlers behind the shared authentication middleware.
   - Use `rbac.RequireAny` / `rbac.RequireAll` helpers to guard permissions early.
2. **Parse Input**
   - Prefer dedicated request structs with explicit fields.
   - Decode form data with `r.ParseForm()` before accessing values.
3. **Validate**
   - Reuse `shared.Validate` utilities backed by go-playground/validator.
   - Always whitelist sort columns and filter keys.
4. **Execute Use Case**
   - Delegate to a service layer that depends on a repository-owned interface.
   - Keep generated `internal/sqlc` types and `pgtype` null/database wrappers inside PostgreSQL repository adapters.
   - Record audit logs for write operations.
5. **Respond**
   - Use Post/Redirect/Get (PRG) to avoid duplicate submissions.
   - Populate flash messages for user feedback.
   - Render templates with `view.Engine` and the shared `TemplateData` struct.

## 2. Pagination, Sorting, and Filtering

- Accept `page`, `per_page`, `sort`, and `direction` query params.
- Sanitize `sort` and `direction` against package-level allow lists.
- Store pagination metadata in `shared.Pagination` and pass it to templates.
- For filters, declare explicit allow lists (e.g. map[string]FilterHandler) and ignore unknown keys.

## 3. Error Handling

- Convert validation issues into user-friendly messages rendered in the template.
- Log unexpected errors with context (user ID, route).
- Never send `err.Error()` or a database/driver error directly to a client.
- For plain-text endpoints, use `shared.WriteError` when the status is inferred or `shared.WriteErrorStatus` when the endpoint has an explicit status contract.
- For JSON endpoints, use `shared.RespondJSONError` or `shared.JSONErrorFrom`; preserve a module-specific response envelope only when the API contract requires it.
- For redirects and form errors, use `shared.UserSafeMessage(err)` after logging the underlying error where useful.

The shared boundary classifies wrapped domain sentinels into `401`, `403`, `400`,
`404`, and `409`; unknown errors return a generic `500` message. Handlers should
wrap or return shared sentinels such as `shared.ErrNotFound`,
`shared.ErrValidation`, and `shared.ErrConflict` so that classification remains
consistent across SSR, JSON, and RFC 7807 responses.

Example:

```go
if err := service.Update(ctx, input); err != nil {
	logger.Error("update record", slog.Any("error", err))
	shared.WriteError(w, err)
	return
}
```

Do not pass `*sqlc.Queries`, `sqlc.*Params`, or `pgtype.*` values through service,
domain, or handler interfaces. Define a local input/row contract and map it in
the repository implementation instead.

Scope queries in SQL, not only in the service: whatever names a row of a
company-scoped table, by its id, its number or code, or the id of its parent, must
also compare `company_id` with a parameter (child tables join their company-bearing
parent). To select the company and compare it afterwards is not enough, and neither
is `$1 = 0 OR company_id = $1`. A change that finds no row has to fail: see
`shared.Changed` and `shared.ChangedBy`. `make tenancy-check` (part of
`make release-check`) runs `scripts/tenancycheck`, which learns the company-scoped
tables from `migrations/*.up.sql` and looks at `sql/queries` and at the SQL that is
written in Go. The list of exceptions, `scripts/tenancycheck/allowlist.txt`, is
empty: pass the company down to the query instead of adding to it. A job that was
queued without a company asks for it with a `CompanyOf...` query, which returns
nothing else.

The company has to be that of the row, or of something that the row cannot be there
without: an `EXISTS` about another table, a `LEFT JOIN`, or a query in `WITH` that finds
its own row by id says nothing about whose it is.

The check does not see lists that are not limited to a company at all, records that have
no `company_id` of their own (the lines of a document, stock adjustments and counts,
events of a bank: join what they belong to), and what is sent to a transaction (`tx`):
lock the row that it is about in its company first. Nor does it see conditions
that are put together with `strings.Join` or a `strings.Builder` (it follows `+=`), a
`SELECT` from a table whose name is filled in at run time, a row that is named by
several columns at once or inside of a function, and what an `OR` leaves open. Write the
company into the text of the statement there, and add a lookup to
`cmd/odyssey/tenant_queries_integration_test.go`.

## 4. Testing

- Write table-driven tests covering:
  - Authorization matrix.
  - Happy path with valid data.
  - Invalid input (validation + business rules).
  - Pagination/sort/filter combinations.
- Use the existing test helpers to create sessions and CSRF tokens.

## 5. Templates

- Keep templates free of business logic; pass computed values from handlers.
- Share partials for flash messages, pagination controls, and table headers.
- Ensure forms include hidden CSRF token inputs.

Adhering to these patterns keeps our handlers predictable, testable, and easy to maintain.

## Pages that change a record

Two people can open the same record, and the second to save would undo the changes of the first. So the page sends
back what the record was like when it was read:

- the form has `<input type="hidden" name="seen" value="{{ .Seen }}">` (`view.TemplateData.Seen`, filled for every page);
- the route is in `editPages` (`internal/app/edits.go`), with the query for the state of the record and its lines;
- what saves it asks `shared.StillAsSeen(ctx)` first and shows `shared.ErrChangedMeanwhile` like any other error.

After an error the page shows what was typed, for the same record. `TestRealisticEditPagesNoticeOthers` finds a
route that changes a record and is in neither list.

## Forms that post at once

An action on a document changes its status, and that happens once. A form without a document, such as a stock
transfer or a part of a payment, has nothing to check against when somebody sends it again because the answer was
lost. Such a form has `<input type="hidden" name="once" value="{{ .Once }}" autocomplete="off">`. The handler calls the
service with `shared.OnceOnly(r, "name of the action")`, and the transaction starts with `shared.FirstTime(ctx, tx)`.
Programs that send these forms may give an `Idempotency-Key` header instead. An action that books several things in
one request, such as a payment batch, must not ask for it. `TestNothingHappensTwice` sends the
actions of a whole trade twice at the same moment.

## Records of another company

`internal/app/record_access.go` refuses a request that names a record of another
company before any handler runs. It knows the company of a record from two tables:

- `pathRecords`: the route pattern up to the parameter, for example
  `/payroll/{id}`, and the query that finds the owner. `ownedBy("payroll_runs")`
  is enough for a table with a `company_id`.
- `recordForms`: the ids that the forms and JSON bodies of a module name. The
  table is given for each module, because `department_id` in HR is not the one in
  accounting. Filters in the address of a page are not checked: a list is limited
  to the company and shows nothing for a foreign record.

Add an entry with each new route or field. What has no company, or is judged by
the module, goes into `otherPaths` or `otherFields` with the reason; read the code
before you write one. The tests that hold this together:

- `TestEveryRecordInAPathHasAnOwner` and `TestEveryRecordInAFormHasAnOwner` fail
  on a missing entry. The second reads the syntax tree of the handlers, so an
  untagged JSON field counts too.
- `TestRealisticRecordTablesFitTheirModules` fails when the table of a field
  belongs to another module.
- `TestRealisticRecordAccess` runs every query against the schema and tries the
  demo data as its own company, as another one and without any.

The check does not replace the filter in the query. Lists, record numbers,
workers and API keys do not pass through it, and it leaves records without a
company to the module.
