package main

import (
	"regexp"
	"slices"
	"strings"
)

// scope is one SELECT, UPDATE or DELETE of a statement and the tables that it is about. What is in parentheses is a scope
// of its own when it is a query, so that an id is looked for in the tables that it can belong to.
type scope struct {
	outer  *scope
	text   string            // with "()" for the queries inside
	filter string            // what restricts it: from its FROM or WHERE on, with the queries inside
	tables map[string]string // by alias
	first  string            // the alias of the table that it reads or changes
}

var (
	queryStartRe = regexp.MustCompile(`(?i)^\s*(?:SELECT|UPDATE|DELETE|WITH|INSERT)\b`)
	orRe         = regexp.MustCompile(`(?i)\bOR\b`)
	unionRe      = regexp.MustCompile(`(?i)\b(?:UNION(?:\s+ALL)?|EXCEPT|INTERSECT)\b`)
	tableRe      = regexp.MustCompile(`(?i)\b(FROM|JOIN|UPDATE|USING)\s+(?:ONLY\s+)?([a-z_][\w."]*)(?:\s+(?:AS\s+)?([a-z_]\w*))?`)
	fromListRe   = regexp.MustCompile(`(?i)^\s*,\s*([a-z_][\w."]*)(?:\s+(?:AS\s+)?([a-z_]\w*))?`)
	filterRe     = regexp.MustCompile(`(?i)\bFROM\b|\bWHERE\b`)
)

// Words that follow a table and are not its alias.
var notAliases = []string{"set", "where", "on", "using", "left", "right", "inner", "outer", "full", "cross", "join", "natural", "order", "group", "having",
	"limit", "offset", "for", "returning", "union", "except", "intersect", "window", "as", "values", "select", "from", "tablesample", "when"}

var (
	argRe       = regexp.MustCompile(`(?i)sqlc\.n?arg\(\s*'?(\w+)'?\s*\)`)
	literalRe   = regexp.MustCompile(`'(?:[^']|'')*'`)
	isTheSameRe = regexp.MustCompile(`(?i)\bIS\s+NOT\s+DISTINCT\s+FROM\b`)
	isAnotherRe = regexp.MustCompile(`(?i)\bIS\s+DISTINCT\s+FROM\b`)
)

// plain writes a statement without what would be taken for something else: texts, and FROM as an operator.
func plain(sql string) string {
	sql = literalRe.ReplaceAllString(argRe.ReplaceAllString(sql, "@$1"), "''")
	return isAnotherRe.ReplaceAllString(isTheSameRe.ReplaceAllString(sql, "="), "<>")
}

// topLevel returns the matches that are not in parentheses, such as the FROM of EXTRACT(YEAR FROM day).
func topLevel(re *regexp.Regexp, sql string) []int {
	depth, last := 0, 0
	for _, at := range re.FindAllStringIndex(sql, -1) {
		depth += strings.Count(sql[last:at[0]], "(") - strings.Count(sql[last:at[0]], ")")
		if last = at[0]; depth == 0 {
			return at
		}
	}
	return nil
}

// scopes takes a statement apart.
func scopes(sql string) []*scope {
	sql = plain(sql)
	var all []*scope
	var take func(sql string, outer *scope)
	take = func(sql string, outer *scope) {
		// The parts of a UNION do not share their tables.
		from := 0
		var parts []string
		depth := 0
		bounds := unionRe.FindAllStringIndex(sql, -1)
		for i := 0; i < len(sql); i++ {
			switch sql[i] {
			case '(':
				depth++
			case ')':
				depth--
			}
			if len(bounds) > 0 && i == bounds[0][0] {
				if depth == 0 {
					parts = append(parts, sql[from:i])
					from = bounds[0][1]
				}
				bounds = bounds[1:]
			}
		}
		for _, part := range append(parts, sql[from:]) {
			s := &scope{outer: outer, tables: map[string]string{}}
			all = append(all, s)
			var own strings.Builder
			var inner []string
			for i := 0; i < len(part); i++ {
				if part[i] == '(' {
					if body := parenBody(part, i); queryStartRe.MatchString(body) {
						inner = append(inner, body)
						own.WriteString("()")
						i += len(body) + 1
						continue
					}
				}
				own.WriteByte(part[i])
			}
			s.text = own.String()
			s.filter = afterFilter(part, s.text)
			s.findTables()
			for _, body := range inner {
				take(body, s)
			}
		}
	}
	take(sql, nil)
	return all
}

// afterFilter is the part of a scope from its own first FROM or WHERE on. own is the scope without the queries in it.
func afterFilter(full, own string) string {
	at := topLevel(filterRe, own)
	if at == nil {
		return ""
	}
	// How many of its own words come before, to find the same place in the full text.
	depth, seen := 0, 0
	for i := 0; i < len(full); i++ {
		if depth == 0 {
			if seen == at[0] {
				return full[i:]
			}
		}
		if full[i] == '(' && depth == 0 {
			if body := parenBody(full, i); queryStartRe.MatchString(body) {
				i += len(body) + 1
				seen += 2
				continue
			}
		}
		seen++
	}
	return ""
}

func (s *scope) findTables() {
	add := func(table, alias string) {
		table, alias = normalizeName(table), strings.ToLower(alias)
		if alias == "" || slices.Contains(notAliases, alias) {
			alias = table
		}
		if _, ok := s.tables[alias]; !ok {
			s.tables[alias] = table
		}
		if s.first == "" {
			s.first = alias
		}
	}
	for _, m := range tableRe.FindAllStringSubmatchIndex(s.text, -1) {
		table := s.text[m[4]:m[5]]
		before := s.text[:m[0]]
		if strings.EqualFold(s.text[m[2]:m[3]], "FROM") && strings.Count(before, "(") != strings.Count(before, ")") {
			continue
		}
		if notTables[strings.ToLower(table)] || slices.Contains(notAliases, strings.ToLower(table)) {
			continue
		}
		alias := ""
		if m[6] >= 0 {
			alias = s.text[m[6]:m[7]]
		}
		add(table, alias)
		rest := s.text[m[1]:]
		for more := fromListRe.FindStringSubmatchIndex(rest); more != nil; more = fromListRe.FindStringSubmatchIndex(rest) {
			alias = ""
			if more[4] >= 0 {
				alias = rest[more[4]:more[5]]
			}
			add(rest[more[2]:more[3]], alias)
			rest = rest[more[1]:]
		}
	}
}

// table resolves the alias of a column, from the inside out; without one it is the first table of the scope.
func (s *scope) table(alias string) string {
	if alias == "" {
		return s.tables[s.first]
	}
	for at := s; at != nil; at = at.outer {
		if table, ok := at.tables[strings.ToLower(alias)]; ok {
			return table
		}
	}
	return ""
}

const (
	parameter = `(?:\$(?:\d+|%d| … )|@\w+)(?:::\w+(?:\[\])?)?`
	// The companies on both sides of an elimination, and that of a line in a journal, have names of their own.
	companyColumn = `(?:\w+\.)?(?:dim_|source_|target_)?company_id\b`
)

var (
	// company_id = $1, COALESCE(i.company_id, s.company_id) = $1, company_id = ANY($1), $1 IN (source_company_id, target_company_id)
	companyIsRe = regexp.MustCompile(`(?i)\b` + companyColumn + `(?:\s|\)|::\w+|,\s*[\w.$@:]+)*(?:=|IN\b)\s*(?:(?:ANY|NULLIF)\s*)?(?:\(\s*)*` + parameter +
		`|` + parameter + `\s*=\s*(?:COALESCE\(\s*)?` + companyColumn + `|` + parameter + `\s+IN\s*\(\s*` + companyColumn)
	// Stock is moved in a warehouse, and that is of one company: what else a movement names has to be of the same.
	companyOfWarehouseRe = regexp.MustCompile(`(?i)\b` + companyColumn + `\s*=\s*(?:ANY\s*)?\(\s*SELECT\s+(?:\w+\.)?company_id\s+FROM\s+warehouses\b`)
	// $1 = 0 OR company_id = $1 asks for nothing when the caller says so.
	anyCompanyRe = regexp.MustCompile(`(?i)(?:\bNOT\s+)?` + parameter + `(?:\s*=\s*0|\s+IS\s+NULL)?\s+OR\s+` + companyColumn + `\s*=\s*(?:ANY\s*\(\s*)?` + parameter +
		`|` + companyColumn + `\s*=\s*(?:ANY\s*\(\s*)?` + parameter + `\)?\s+OR\s+(?:NOT\s+)?` + parameter + `(?:\s*=\s*0|\s+IS\s+NULL|\s*\)|\s+OR\b|\s+AND\b)`)
	// number = $1, d.id = ANY($1), $1 = id
	comparedRe = regexp.MustCompile(`(?i)(?:\b(\w+)\.)?\b(\w+)\s*(?:=\s*(?:ANY\s*\(\s*)?|IN\s*\(\s*)` + parameter + `|` + parameter + `\s*=\s*(?:(\w+)\.)?(\w+)\b`)
	numberRe   = regexp.MustCompile(`^(?:number|code|sku|\w+_number|\w+_code)$`)
	ownerRe    = regexp.MustCompile(`(?i)^(?:\w+\.)?(?:company|branch|warehouse)(?:_id)?$`)
	listedRe   = regexp.MustCompile(`(?i)^\s*SELECT\s+(?:DISTINCT\s+)?`)
	plainIDRe  = regexp.MustCompile(`(?i)^(?:(\w+)\.)?id$`)
	coalesceRe = regexp.MustCompile(`(?i)^COALESCE\(([^()]*)\)$`)
)

// Columns that name somebody or something of no company: a user, a role, or a group of companies.
var ofNoCompany = []string{"user_id", "actor_id", "owner_id", "approver_id", "signer_id", "role_id", "group_id"}

// What somebody has decided or linked to their account is theirs in every company. Only a condition without any OR says so.
var personIsRe = regexp.MustCompile(`(?i)\b(?:user_id|actor_id)\s*=\s*` + parameter)

// rowOf returns the table of a company in which a statement names a row, or the rows that belong to one, unless it says
// whose they are. A row is named by its id, also as the id of something that is joined to a table of a company, by its
// number or code, and the rows of a parent by the id of that. inGo is a statement that is written in Go.
func rowOf(sql string, tables map[string]bool, inGo bool) string {
	all := scopes(sql)
	for i, s := range all {
		if s.saysWhose() || s.asksWhose(inGo || i > 0) {
			continue
		}
		at := topLevel(filterRe, s.text)
		if at == nil {
			continue
		}
		joined := ""
		for _, table := range s.tables {
			if tables[table] && (joined == "" || table < joined) {
				joined = table
			}
		}
		for _, m := range comparedRe.FindAllStringSubmatch(s.text[at[0]:], -1) {
			alias, column := m[1]+m[3], strings.ToLower(m[2]+m[4])
			table := s.table(alias)
			switch {
			case column == "id" && tables[table]:
				return table
			case column == "id" && table != "companies" && joined != "":
				return joined
			case !tables[table] || slices.Contains(ofNoCompany, column) || strings.HasSuffix(column, "company_id"):
			case numberRe.MatchString(column), strings.HasSuffix(column, "_id"):
				return table
			}
		}
	}
	return ""
}

// saysWhose reports whether a scope, or one around it, compares a company with a parameter.
func (s *scope) saysWhose() bool {
	for ; s != nil; s = s.outer {
		if at := topLevel(filterRe, s.text); at != nil && personIsRe.MatchString(s.text[at[0]:]) && !orRe.MatchString(s.text[at[0]:]) {
			return true
		}
		if companyIsRe.MatchString(anyCompanyRe.ReplaceAllString(s.filter, "")) || companyOfWarehouseRe.MatchString(s.filter) {
			return true
		}
		for _, m := range comparedRe.FindAllStringSubmatch(s.text, -1) {
			if strings.EqualFold(m[2]+m[4], "id") && s.table(m[1]+m[3]) == "companies" {
				return true
			}
		}
	}
	return false
}

// asksWhose reports whether a scope asks for the owners of a row and for nothing else: its company, or that and where it is
// with the id that it was asked for. Whoever asks has to compare the answer, so a query in sql/queries has to say even
// more clearly that it returns a company.
func (s *scope) asksWhose(alsoWhere bool) bool {
	at := topLevel(filterRe, s.text)
	list := listedRe.FindString(s.text)
	if at == nil || list == "" {
		return false
	}
	owners := 0
	for _, column := range splitList(s.text[len(list):at[0]]) {
		id := plainIDRe.FindStringSubmatch(column)
		switch {
		case id != nil && s.table(id[1]) == "companies":
			owners++
		case alsoWhere && id != nil:
		case alsoWhere && isOwner(column):
			owners++
		default:
			return false
		}
	}
	return owners > 0
}

func isOwner(column string) bool {
	if m := coalesceRe.FindStringSubmatch(column); m != nil {
		for _, part := range splitList(m[1]) {
			if !ownerRe.MatchString(part) {
				return false
			}
		}
		return true
	}
	return ownerRe.MatchString(column)
}

// splitList splits at the commas that are not in parentheses.
func splitList(list string) []string {
	var parts []string
	depth, from := 0, 0
	for i := range len(list) {
		switch list[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(list[from:i]))
				from = i + 1
			}
		}
	}
	return append(parts, strings.TrimSpace(list[from:]))
}
