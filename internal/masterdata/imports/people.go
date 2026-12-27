package imports

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/hr/compensation"
	"github.com/odyssey-erp/odyssey-erp/internal/hr/employees"
	"github.com/odyssey-erp/odyssey-erp/internal/importfile"
	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Employees writes employees with the history of their job.
type Employees interface {
	CreateTx(ctx context.Context, tx pgx.Tx, in employees.CreateInput) (employees.Employee, error)
	UpdateTx(ctx context.Context, tx pgx.Tx, companyID, id int64, in employees.UpdateInput) (employees.Employee, error)
}

// Salaries writes the first salary of an employee.
type Salaries interface {
	CreateInitialTx(ctx context.Context, tx compensation.DBTX, companyID, employeeID int64, in compensation.ChangeInput) (compensation.Assignment, error)
}

// The columns of an employee, in the order of the queries. What is sensitive and what they earn are only there for
// those who may change them: for others the headings are not known, and no value of them is read.
var (
	jobColumns = []column{
		{Key: "code", Indonesian: "Nomor karyawan", English: "Employee number", Also: []string{"Nomor", "Number", "NIP"}, Needed: true, Longest: 50, Example: "K-001"},
		{Key: "name", Indonesian: "Nama", English: "Name", Needed: true, Example: "Sri Contoh"},
		{Key: "email", Indonesian: "Email", English: "Email", Needed: true, Example: "sri@example.com"},
		{Key: "phone", Indonesian: "Telepon", English: "Phone", Also: phone.Also, Longest: 50, Example: "0812-0000-0000"},
		{Key: "hired", Indonesian: "Tanggal masuk", English: "Hire date", Needed: true, Kind: importfile.Date, Example: "2024-02-01"},
		{Key: "employment", Indonesian: "Hubungan kerja", English: "Employment type", Kind: importfile.Choice, Example: "Tetap", Options: []importfile.Option{
			{Value: employees.EmploymentPermanent, Label: "Tetap / Permanent"}, {Value: employees.EmploymentContract, Label: "Kontrak / Contract"}, {Value: employees.EmploymentProbation, Label: "Percobaan / Probation"}, {Value: employees.EmploymentIntern, Label: "Magang / Intern"}}},
		{Key: "department", Indonesian: "Departemen", English: "Department", Help: "Kodenya / Its code"},
		{Key: "position", Indonesian: "Jabatan", English: "Position", Help: "Kodenya / Its code"},
		{Key: "manager", Indonesian: "Atasan", English: "Manager", Help: "Nomor karyawannya, juga dari berkas ini / Their employee number, also one of this file"},
		{Key: "gender", Indonesian: "Jenis kelamin", English: "Gender", Kind: importfile.Choice, Options: []importfile.Option{{Value: "MALE", Label: "Laki-laki / Male", Also: []string{"L", "pria"}}, {Value: "FEMALE", Label: "Perempuan / Female", Also: []string{"P", "wanita"}}, {Value: "OTHER", Label: "Lainnya / Other"}}},
		{Key: "marital", Indonesian: "Status perkawinan", English: "Marital status", Kind: importfile.Choice, Options: []importfile.Option{{Value: "SINGLE", Label: "Belum kawin / Single"}, {Value: "MARRIED", Label: "Kawin / Married"}, {Value: "DIVORCED", Label: "Cerai hidup / Divorced"}, {Value: "WIDOWED", Label: "Cerai mati / Widowed"}}},
		{Key: "dependents", Indonesian: "Tanggungan", English: "Dependents", Kind: importfile.Whole},
		{Key: "contract_start", Indonesian: "Kontrak mulai", English: "Contract starts", Kind: importfile.Date},
		{Key: "contract_end", Indonesian: "Kontrak berakhir", English: "Contract ends", Kind: importfile.Date},
		{Key: "probation_end", Indonesian: "Percobaan berakhir", English: "Probation ends", Kind: importfile.Date},
	}
	sensitiveColumns = []column{
		{Key: "born", Indonesian: "Tanggal lahir", English: "Date of birth", Kind: importfile.Date},
		{Key: "national_id", Indonesian: "NIK", English: "National ID", Longest: 50},
		{Key: "tax_id", Indonesian: "NPWP", English: "Tax number", Longest: 50},
		{Key: "address1", Indonesian: "Alamat", English: "Address"},
		{Key: "address2", Indonesian: "Alamat 2", English: "Address line 2"},
		{Key: "city", Indonesian: "Kota", English: "City", Longest: 100},
		{Key: "province", Indonesian: "Provinsi", English: "Province", Longest: 100},
		{Key: "postal_code", Indonesian: "Kode pos", English: "Postal code", Longest: 20},
		{Key: "country", Indonesian: "Negara", English: "Country", Longest: 100},
	}
	salaryColumns = []column{
		{Key: "salary", Indonesian: "Gaji pokok", English: "Base salary", Kind: importfile.Money, Digits: 15, Help: "Berlaku sejak tanggal masuk; hanya untuk karyawan yang belum memiliki gaji / From the hire date on; only for employees who have none yet"},
		{Key: "ptkp", Indonesian: "PTKP", English: "PTKP", Kind: importfile.Choice, Options: ptkp()},
		{Key: "bpjs_health", Indonesian: "BPJS Kesehatan", English: "BPJS Health", Kind: importfile.YesNo},
		{Key: "bpjs_employment", Indonesian: "BPJS Ketenagakerjaan", English: "BPJS Employment", Kind: importfile.YesNo},
		{Key: "bank_code", Indonesian: "Bank", English: "Bank", Longest: 50},
		{Key: "bank_account", Indonesian: "Nomor rekening", English: "Bank account number", Longest: 50},
		{Key: "bank_name", Indonesian: "Nama pemilik rekening", English: "Account holder"},
	}
)

func ptkp() (options []importfile.Option) {
	for _, code := range employees.PTKPCodes {
		options = append(options, importfile.Option{Value: code, Label: code, Also: []string{strings.ReplaceAll(code, "/", "")}})
	}
	return options
}

func employeeKind(people Employees, salaries Salaries) Kind {
	return Kind{
		Key: "employees", Name: "Karyawan / Employees", Most: 2000, Rights: []string{shared.PermHREmployeeAdmin}, Route: "GET /hr/employees",
		Note: "Departemen dan jabatan harus sudah ada. Data pribadi dan gaji hanya diterima dari orang yang boleh mengubahnya. Jabatan, atasan dan gaji karyawan yang sudah ada berubah pada tanggal tertentu, jadi ubahlah di halamannya. / Departments and positions have to be there already. Personal data and salaries are only taken from people who may change them. The job, manager and salary of an employee who is there already change on a certain day, so change them on their page.",
		columns: func(who Who) []column {
			columns := slices.Clone(jobColumns)
			if who.may(shared.PermHREmployeeSensitive) {
				columns = append(columns, sensitiveColumns...)
			}
			if who.may(shared.PermHRCompensationAdmin) {
				columns = append(columns, salaryColumns...)
			}
			return columns
		},
		initial: map[string]string{"employment": employees.EmploymentPermanent, "dependents": "0"},
		find:    findEmployees, check: checkEmployees,
		save: func(ctx context.Context, tx pgx.Tx, who Who, p *Plan) error {
			return saveEmployees(ctx, tx, who, p, people, salaries)
		},
	}
}

func findEmployees(ctx context.Context, q *sqlc.Queries, who Who, t importfile.Table, lock bool) (*known, error) {
	numbers := codes(t, "code")
	if lock {
		if err := q.LockEmployeesForImport(ctx, sqlc.LockEmployeesForImportParams{CompanyID: who.CompanyID, Codes: numbers}); err != nil {
			return nil, err
		}
	}
	rows, err := q.EmployeesForImport(ctx, sqlc.EmployeesForImportParams{CompanyID: who.CompanyID, Codes: numbers})
	if err != nil {
		return nil, err
	}
	salaries := map[string][]string{}
	if t.Place("salary") >= 0 {
		paid, err := q.SalariesForImport(ctx, sqlc.SalariesForImportParams{CompanyID: who.CompanyID, Codes: numbers})
		if err != nil {
			return nil, err
		}
		for _, r := range paid {
			salaries[r.EmployeeNumber] = r.Record
		}
	}
	k := &known{records: map[string]record{}, choices: map[string]map[string]bool{"department": {}, "position": {}, "manager": {}}}
	for _, r := range rows {
		values := r.Record[:len(jobColumns)]
		if t.Place("national_id") >= 0 {
			values = r.Record
		}
		if t.Place("salary") >= 0 {
			paid := salaries[r.Record[0]]
			if paid == nil {
				paid = make([]string, len(salaryColumns))
			}
			values = append(slices.Clone(values), paid...)
		}
		k.records[r.Record[0]] = record{r.ID, false, values}
	}
	departments, err := q.DepartmentsForImport(ctx, sqlc.DepartmentsForImportParams{CompanyID: who.CompanyID, Codes: codes(t, "department")})
	if err != nil {
		return nil, err
	}
	for _, d := range departments {
		k.choices["department"][d.Code] = true
	}
	positions, err := q.PositionsForImport(ctx, sqlc.PositionsForImportParams{CompanyID: who.CompanyID, Codes: codes(t, "position")})
	if err != nil {
		return nil, err
	}
	for _, d := range positions {
		k.choices["position"][d.Code] = true
	}
	managers, err := q.ManagersForImport(ctx, sqlc.ManagersForImportParams{CompanyID: who.CompanyID, Codes: codes(t, "manager")})
	for _, m := range managers {
		k.choices["manager"][m.EmployeeNumber] = true
	}
	for _, number := range numbers { // of this file
		k.choices["manager"][number] = true
	}
	return k, err
}

// changedOnTheirPage are the columns that change on a certain day.
var changedOnTheirPage = []string{"employment", "department", "position", "manager"}

func checkEmployees(p *Plan, k *known) {
	added := map[string]string{} // the manager of each new one
	for _, e := range p.in(New) {
		added[e.Code] = p.get(e, "manager")
	}
	for _, e := range p.in(New, Changed) {
		salary, gave := p.get(e, "salary"), false
		had := e.id != 0 && p.place("salary") >= 0 && k.records[e.Code].values[p.place("salary")] != ""
		for _, c := range e.Changes {
			of := slices.ContainsFunc(salaryColumns, func(s column) bool { return s.Key == c.Column.Key })
			gave = gave || of
			if e.id != 0 && slices.Contains(changedOnTheirPage, c.Column.Key) || of && had {
				e.refuse(c.Column.Indonesian+" berubah pada tanggal tertentu; ubah di halaman karyawan", c.Column.English+" changes on a certain day; change it on the page of the employee")
			}
		}
		if gave && !had && (salary == "" || p.get(e, "ptkp") == "") {
			e.refuse("Gaji pokok dan PTKP diisi bersama", "Base salary and PTKP go together")
		}
		if address := p.get(e, "email"); salesshared.Validate.Var(address, "email") != nil {
			e.refuse(fmt.Sprintf("Email: %q bukan alamat email", address), fmt.Sprintf("Email: %q is no email address", address))
		}
		if start, end := p.get(e, "contract_start"), p.get(e, "contract_end"); start != "" && end != "" && end < start {
			e.refuse("Kontrak berakhir sebelum mulai", "The contract ends before it starts")
		}
		// Somebody new needs their manager first, so there has to be one whom nobody else in the file manages.
		up, steps := added[e.Code], 0
		for up != "" && up != e.Code && steps <= len(added) {
			up, steps = added[up], steps+1
		}
		if e.id == 0 && up != "" {
			e.refuse("Atasan: karyawan ini akan menjadi atasan dari atasannya sendiri", "Manager: this employee would manage their own manager")
		}
	}
}

func day(text string) *time.Time {
	t, err := time.Parse(time.DateOnly, text)
	if err != nil {
		return nil
	}
	return &t
}

func (p *Plan) profile(e *Entry) employees.Profile {
	get := func(key string) string { return p.get(e, key) }
	return employees.Profile{DateOfBirth: day(get("born")), Gender: get("gender"), NationalID: get("national_id"), TaxID: get("tax_id"), MaritalStatus: get("marital"), DependentsCount: int(amount(get("dependents"))), Phone: get("phone"),
		AddressLine1: get("address1"), AddressLine2: get("address2"), City: get("city"), Province: get("province"), PostalCode: get("postal_code"), Country: get("country"),
		ContractStartDate: day(get("contract_start")), ContractEndDate: day(get("contract_end")), ProbationEndDate: day(get("probation_end"))}
}

// pay is what a row says about the salary, nil if it says nothing.
func (p *Plan) pay(e *Entry, who Who) *compensation.ChangeInput {
	if place := p.place("salary"); place < 0 || e.given[place] == "" || !slices.ContainsFunc(e.Changes, func(c Change) bool { return c.Column.Key == "salary" }) {
		return nil
	}
	get := func(key string) string { return p.get(e, key) }
	return &compensation.ChangeInput{EffectiveFrom: *day(get("hired")), BaseSalary: get("salary"), PTKPCode: get("ptkp"), BPJSHealth: get("bpjs_health") != importfile.No, BPJSEmployment: get("bpjs_employment") != importfile.No,
		BankCode: get("bank_code"), BankAccountNumber: get("bank_account"), BankAccountName: get("bank_name"), Reason: "Imported", ActorID: who.UserID}
}

func saveEmployees(ctx context.Context, tx pgx.Tx, who Who, p *Plan, people Employees, salaries Salaries) error {
	q := sqlc.New(tx)
	find := map[string]map[string]*int64{"department": {}, "position": {}, "manager": {}}
	departments, err := q.DepartmentsForImport(ctx, sqlc.DepartmentsForImportParams{CompanyID: who.CompanyID, Codes: codes(p.Table, "department")})
	if err != nil {
		return err
	}
	for _, d := range departments {
		find["department"][d.Code] = &d.ID
	}
	positions, err := q.PositionsForImport(ctx, sqlc.PositionsForImportParams{CompanyID: who.CompanyID, Codes: codes(p.Table, "position")})
	if err != nil {
		return err
	}
	for _, d := range positions {
		find["position"][d.Code] = &d.ID
	}
	managers, err := q.ManagersForImport(ctx, sqlc.ManagersForImportParams{CompanyID: who.CompanyID, Codes: codes(p.Table, "manager")})
	if err != nil {
		return err
	}
	for _, m := range managers {
		find["manager"][m.EmployeeNumber] = &m.ID
	}
	id := func(e *Entry, key string) (*int64, error) {
		value := p.get(e, key)
		if found := find[key][value]; value == "" || found != nil {
			return found, nil
		}
		return nil, ErrMeanwhile
	}
	for _, e := range p.in(Changed) {
		// The account of the employee is not in the file and stays.
		user, err := q.AccountOfEmployee(ctx, sqlc.AccountOfEmployeeParams{ID: e.id, CompanyID: who.CompanyID})
		if err != nil {
			return err
		}
		in := employees.UpdateInput{EmployeeNumber: e.Code, Name: p.get(e, "name"), Email: p.get(e, "email"), HireDate: *day(p.get(e, "hired")), Profile: p.profile(e), IncludeSensitive: who.may(shared.PermHREmployeeSensitive), ActorID: who.UserID}
		if user.Valid {
			in.UserID = &user.Int64
		}
		if _, err := people.UpdateTx(ctx, tx, who.CompanyID, e.id, in); err != nil {
			return err
		}
		if pay := p.pay(e, who); pay != nil {
			if _, err := salaries.CreateInitialTx(ctx, tx, who.CompanyID, e.id, *pay); err != nil {
				return err
			}
		}
	}
	// Managers come before those whom they manage.
	waiting := p.in(New)
	for len(waiting) > 0 {
		var next []*Entry
		later := map[string]bool{}
		for _, e := range waiting {
			later[e.Code] = true
		}
		for _, e := range waiting {
			if later[p.get(e, "manager")] {
				next = append(next, e)
				continue
			}
			in := employees.CreateInput{CompanyID: who.CompanyID, EmployeeNumber: e.Code, Name: p.get(e, "name"), Email: p.get(e, "email"), HireDate: *day(p.get(e, "hired")), Profile: p.profile(e), EmploymentType: p.get(e, "employment"), Compensation: p.pay(e, who), ActorID: who.UserID}
			for key, target := range map[string]**int64{"department": &in.DepartmentID, "position": &in.PositionID, "manager": &in.ManagerID} {
				if *target, err = id(e, key); err != nil {
					return err
				}
			}
			made, err := people.CreateTx(ctx, tx, in)
			if err != nil {
				return err
			}
			find["manager"][e.Code] = &made.ID
			delete(later, e.Code)
		}
		if len(next) == len(waiting) {
			return errors.New("imports: employees who manage each other")
		}
		waiting = next
	}
	return nil
}
