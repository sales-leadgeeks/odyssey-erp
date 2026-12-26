package main

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// scope is one SELECT, UPDATE or DELETE of a statement and the tables that it is about. What is in parentheses is a scope
// of its own when it is a query, so that an id is looked for in the tables that it can belong to.
type scope struct {
	outer  *scope
	text   string            // with "()" for the queries inside
	tables map[string]string // by alias, empty for a query in FROM
	first  string            // the alias of the table that it reads or changes
	inner  []*query          // in the order of the "()"
}

// query is a query inside another.
type query struct {
	at     int      // where its "()" is in the text around it
	scopes []*scope // more than one for a UNION
	asked  bool     // whether it is limited is being asked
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
	someTableRe = regexp.MustCompile(`(?i)^(\s*UPDATE|\s*DELETE\s+FROM)\s+\w*(?:%[sv]|\{\w+\}| … )\w*(\s|$)`)
	castRe      = regexp.MustCompile(`(?i)\bCAST\s*\(\s*(` + parameter + `|(?:\w+\.)?\w+)\s+AS\s+[\w\s]+(?:\[\])?\s*\)`)
	wrappedRe   = regexp.MustCompile(`=\s*\(\s*(` + parameter + `)\s*\)`)
	allOfRe     = regexp.MustCompile(`(?i)\(\s*SELECT\s+(?:\*\s+FROM\s+)?unnest\s*\(\s*(` + parameter + `)\s*\)\s*\)`)
	unnestRe    = regexp.MustCompile(`(?i)\bunnest\s*\((?:\s*` + parameter + `\s*,?)+\)\s*(?:WITH\s+ORDINALITY\s+)?(?:AS\s+)?([a-z_]\w*)`)
)

// plain writes a statement without what would be taken for something else: texts, and FROM as an operator.
func plain(sql string) string {
	sql = someTableRe.ReplaceAllString(sql, "$1 "+someTable+"$2")
	sql = literalRe.ReplaceAllString(argRe.ReplaceAllString(sql, "@$1"), "''")
	sql = isAnotherRe.ReplaceAllString(isTheSameRe.ReplaceAllString(sql, "="), "<>")
	sql = wrappedRe.ReplaceAllString(castRe.ReplaceAllString(sql, "$1"), "= $1")
	sql = allOfRe.ReplaceAllString(sql, "($1)")
	// JOIN unnest($1) x ON x = w.id: what comes out of a parameter is one.
	for _, m := range unnestRe.FindAllStringSubmatch(sql, -1) {
		if alias := strings.ToLower(m[1]); !slices.Contains(notAliases, alias) {
			sql = regexp.MustCompile(`(?i)([=(]\s*)`+alias+`\b(?:\.\w+)?`).ReplaceAllString(sql, "$1@"+alias)
			sql = regexp.MustCompile(`(?i)\b`+alias+`(?:\.\w+)?(\s*=)`).ReplaceAllString(sql, "@$0")
			sql = regexp.MustCompile(`(?i)@`+alias+`\.\w+`).ReplaceAllString(sql, "@"+alias)
		}
	}
	return sql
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

// someTable stands for a table whose name is filled in at run time. It may be one of a company.
const someTable = "some_table"

// scopes takes a statement apart.
func scopes(sql string) []*scope {
	sql = plain(sql)
	var all []*scope
	var take func(sql string, outer *scope) []*scope
	take = func(sql string, outer *scope) (found []*scope) {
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
						inner, s.inner = append(inner, body), append(s.inner, &query{at: own.Len()})
						own.WriteString("()")
						i += len(body) + 1
						continue
					}
				}
				own.WriteByte(part[i])
			}
			s.text = own.String()
			s.findTables()
			for i, body := range inner {
				s.inner[i].scopes = take(body, s)
			}
			found = append(found, s)
		}
		return found
	}
	take(sql, nil)
	return all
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
	for _, q := range s.inner {
		if name := q.name(s.text); name != "" {
			s.tables[name] = ""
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
	parameter = `(?:\$(?:\d+|%(?:\[\d+\])?d| … )|@\w+)(?:::\w+(?:\[\])?)?`
	// The companies on both sides of an elimination, and that of a line in a journal, have names of their own.
	companyColumn = `(?:\w+\.)?(?:dim_|source_|target_)?company_id\b`
)

var (
	// company_id = $1, COALESCE(i.company_id, s.company_id) = $1, company_id = ANY($1), $1 IN (source_company_id, target_company_id)
	companyIsRe = regexp.MustCompile(`(?i)\b` + companyColumn + `(?:\s|\)|::\w+|,\s*[\w.$@:]+)*(?:=|IN\b)\s*(?:(?:ANY|NULLIF)\s*)?(?:\(\s*)*` + parameter +
		`|` + parameter + `\s*=\s*(?:COALESCE\(\s*)?` + companyColumn + `|` + parameter + `\s+IN\s*\(\s*` + companyColumn)
	// Stock is moved in a warehouse, and that is of one company: what else a movement names has to be of the same.
	companyOfWarehouseRe = regexp.MustCompile(`(?i)^\s*SELECT\s+(?:\w+\.)?company_id\s+FROM\s+warehouses\b`)
	companyColumnRe      = regexp.MustCompile(`(?i)^(?:dim_)?company_id$`)
	ownCompanyRe         = regexp.MustCompile(`(?i)(?:\b(\w+)\.)?\b(?:dim_|source_|target_)?company_id\b`)
	// $1 = 0 OR company_id = $1 asks for nothing when the caller says so.
	anyCompanyRe = regexp.MustCompile(`(?i)(?:\bNOT\s+)?` + parameter + `(?:\s*=\s*0|\s+IS\s+NULL)?\s+OR\s+` + companyColumn + `\s*=\s*(?:ANY\s*\(\s*)?` + parameter +
		`|` + companyColumn + `\s*=\s*(?:ANY\s*\(\s*)?` + parameter + `\)?\s+OR\s+(?:NOT\s+)?` + parameter + `(?:\s*=\s*0|\s+IS\s+NULL|\s*\)|\s+OR\b|\s+AND\b)`)
	// number = $1, d.id = ANY($1), $1 = id
	comparedRe = regexp.MustCompile(`(?i)(?:\b(\w+)\.)?\b(\w+)(?:::\w+)?\s*(?:=\s*(?:ANY\s*\(\s*)?|IN\s*\(\s*)` + parameter + `|` + parameter + `\s*=\s*(?:(\w+)\.)?(\w+)\b`)
	numberRe   = regexp.MustCompile(`^(?:number|code|sku|\w+_number|\w+_code)$`)
	ownerRe    = regexp.MustCompile(`(?i)^(?:\w+\.)?(?:company|branch|warehouse)(?:_id)?$`)
	listedRe   = regexp.MustCompile(`(?i)^\s*SELECT\s+(?:DISTINCT\s+)?`)
	plainIDRe  = regexp.MustCompile(`(?i)^(?:(\w+)\.)?id$`)
	coalesceRe = regexp.MustCompile(`(?i)^COALESCE\(([^()]*)\)$`)
)

// Columns that name somebody or something of no company: a user, a role, or a group of companies.
var ofNoCompany = []string{"user_id", "actor_id", "owner_id", "approver_id", "signer_id", "role_id", "group_id"}

// What somebody has decided or linked to their account is theirs in every company. Only a condition without any OR says so.
var personIsRe = regexp.MustCompile(`(?i)(?:\b(\w+)\.)?\b(?:user_id|actor_id)\s*=\s*` + parameter)

// rowOf returns the table of a company in which a statement names a row, or the rows that belong to one, unless it says
// whose they are. A row is named by its id, also as the id of something that is joined to a table of a company, by its
// number or code, and the rows of a parent by the id of that. inGo is a statement that is written in Go.
func rowOf(sql string, tables map[string]bool, inGo bool) string {
	for i, s := range scopes(sql) {
		if s.asksWhose(inGo || i > 0) {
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
			alias, column := strings.ToLower(m[1]+m[3]), strings.ToLower(m[2]+m[4])
			if alias == "" {
				alias = s.first
			}
			table, found := s.table(alias), ""
			switch {
			case column == "id" && tables[table]:
				found = table
			case column == "id" && table != "companies" && joined != "":
				found = joined
			case !tables[table] || slices.Contains(ofNoCompany, column) || strings.HasSuffix(column, "company_id"):
			case numberRe.MatchString(column), strings.HasSuffix(column, "_id"):
				found = table
			}
			if found != "" && !s.saysWhose(alias, tables) && (tables[table] || !s.eachSaysWhose(tables)) {
				return found
			}
		}
	}
	return ""
}

// place is a table, or a query that stands for one, in a scope.
type place struct {
	in    *scope
	alias string
}

// find resolves an alias from the inside out.
func (s *scope) find(alias string) (place, bool) {
	alias = strings.ToLower(alias)
	for at := s; at != nil; at = at.outer {
		if _, ok := at.tables[alias]; ok {
			return place{at, alias}, true
		}
	}
	return place{}, false
}

var (
	// The parts of a condition. What one of them compares belongs together.
	conditionRe = regexp.MustCompile(`(?i)\b(?:AND|OR|ON|WHERE|JOIN|FROM|SET|GROUP|ORDER|HAVING|RETURNING|SELECT)\b`)
	equalRe     = regexp.MustCompile(`(?:^|[^<>!=])=(?:[^=]|$)`)
	namedRe     = regexp.MustCompile(`(?i)\b([a-z_]\w*)\.\w+`)
	bareRe      = regexp.MustCompile(`(?i)(?:^|[^\w.@$:])([a-z_]\w*)\s*(?:::\w+\s*)?=|=\s*([a-z_]\w*)\s*(?:$|[)\s,])`)
	usingRe     = regexp.MustCompile(`(?i)\bUSING\s*\(`)
	joinRe      = regexp.MustCompile(`(?i)\b(?:(?:LEFT|RIGHT|FULL)(?:\s+OUTER)?\s+JOIN|(?:(?:INNER|CROSS)\s+)?JOIN|WHERE)\b`)
	existsRe    = regexp.MustCompile(`(?i)\bEXISTS\s*$`)
	notRe       = regexp.MustCompile(`(?i)\bNOT\s+(?:EXISTS|IN)\s*$`)
	memberRe    = regexp.MustCompile(`(?i)(?:^|[^\w$@.])(?:(\w+)\.)?(\w+)(?:::\w+)?\s*(?:=\s*(?:ANY|SOME)?|\bIN)\s*$`)
	withRe      = regexp.MustCompile(`(?i)\b(\w+)\s*(?:\([\w\s,]*\)\s*)?\bAS\s+(?:(?:NOT\s+)?MATERIALIZED\s*)?$`)
	derivedRe   = regexp.MustCompile(`(?i)(?:\bFROM|\bJOIN|\bLATERAL|\bUSING|,)\s*$`)
	aliasRe     = regexp.MustCompile(`(?i)^\s*(?:AS\s+)?([a-z_]\w*)`)
)

// noColumns are words that a value is compared with.
var noColumns = []string{"any", "some", "all", "null", "true", "false", "current_date", "current_timestamp", "current_user"}

// name is what a query in FROM is called, empty for others.
func (q *query) name(around string) string {
	if derivedRe.MatchString(around[:q.at]) {
		if m := aliasRe.FindStringSubmatch(around[q.at+2:]); m != nil && !slices.Contains(notAliases, strings.ToLower(m[1])) {
			return strings.ToLower(m[1])
		}
	}
	return ""
}

// with finds the query in WITH that a table stands for, nil for a real one.
func (s *scope) with(table string) *query {
	for at := s; at != nil; at = at.outer {
		for _, q := range at.inner {
			if m := withRe.FindStringSubmatch(at.text[:q.at]); m != nil && strings.EqualFold(m[1], table) {
				return q
			}
		}
	}
	return nil
}

// part is one of the joins of a scope with its conditions, or its WHERE.
type part struct {
	text       string
	start, end int    // in the text of the scope
	optional   bool   // LEFT JOIN
	joined     string // the alias of what is joined
}

// parts are what restricts a scope, from its FROM or WHERE on.
func (s *scope) parts() []part {
	at := topLevel(filterRe, s.text)
	if at == nil {
		return nil
	}
	start := at[0]
	bounds := [][]int{{start, start}}
	for _, at := range joinRe.FindAllStringIndex(s.text[start:], -1) {
		bounds = append(bounds, []int{start + at[0], start + at[1]})
	}
	var all []part
	open := 0 // LEFT JOIN (a JOIN b ON ...) ON ...: all of it is optional
	for i, at := range bounds {
		p := part{start: at[0], end: len(s.text)}
		if i+1 < len(bounds) {
			p.end = bounds[i+1][0]
		}
		p.text = s.text[p.start:p.end]
		kind := strings.ToUpper(s.text[at[0]:at[1]])
		p.optional = open > 0 || strings.HasPrefix(kind, "LEFT")
		if p.optional {
			open = max(0, open+strings.Count(p.text, "(")-strings.Count(p.text, ")"))
		}
		if m := tableRe.FindStringSubmatch(p.text); m != nil {
			p.joined = strings.ToLower(m[3])
			if p.joined == "" || slices.Contains(notAliases, p.joined) {
				p.joined = normalizeName(m[2])
			}
		}
		for _, q := range s.inner {
			if name := q.name(s.text); q.at >= p.start && q.at < p.end && name != "" {
				p.joined = name
			}
		}
		if strings.HasPrefix(kind, "RIGHT") || strings.HasPrefix(kind, "FULL") {
			all = nil // what stands before it need not be there
			p.optional, p.joined = true, ""
		}
		all = append(all, p)
	}
	return all
}

// link says that the rows of a place are only there if those of another one are. The last link of a chain is one to a
// place that may be missing: it counts if something else demands that.
type link struct {
	to   place
	last bool
}

// links are what the conditions of a scope, and with outer also of those around it, bring together.
func (s *scope) links(outer bool) map[place][]link {
	links := map[place][]link{}
	for at := s; at != nil; at = at.outer {
		for _, p := range at.parts() {
			tie := func(a, b place) {
				from, to := place{at, p.joined}, link{to: b}
				if p.optional && a != from {
					to.last = true
				}
				links[a] = append(links[a], to)
			}
			for _, condition := range conditionRe.Split(p.text, -1) {
				if !equalRe.MatchString(condition) {
					continue
				}
				var named []place
				for _, m := range namedRe.FindAllStringSubmatch(condition, -1) {
					if one, ok := at.find(m[1]); ok {
						named = append(named, one)
					}
				}
				for _, m := range bareRe.FindAllStringSubmatch(condition, -1) {
					if word := strings.ToLower(m[1] + m[2]); at.first != "" && !slices.Contains(notAliases, word) && !slices.Contains(noColumns, word) {
						named = append(named, place{at, at.first})
					}
				}
				for _, a := range named {
					for _, b := range named {
						if a != b {
							tie(a, b)
						}
					}
				}
			}
			if usingRe.MatchString(p.text) && p.joined != "" && p.joined != at.first {
				tie(place{at, p.joined}, place{at, at.first})
				tie(place{at, at.first}, place{at, p.joined})
			}
		}
		for _, p := range at.parts() {
			for _, q := range at.inner { // a query in FROM can look at what stands before it
				if name := q.name(at.text); name != "" && name == p.joined {
					for _, one := range q.follows(at) {
						links[place{at, name}] = append(links[place{at, name}], link{to: one})
						links[one] = append(links[one], link{place{at, name}, p.optional})
					}
				}
			}
		}
		if !outer {
			break
		}
	}
	return links
}

// limit is a place whose rows are those of a company. Only its own are if that is said where it is joined with LEFT JOIN.
type limit struct {
	place
	alone bool
}

// limits returns what a scope limits to a company or a person by its own conditions.
func (s *scope) limits(tables map[string]bool) []limit {
	var found []limit
	for _, p := range s.parts() {
		add := func(alias string) {
			one, ok := s.find(cmp.Or(alias, s.first))
			switch {
			case !ok:
			case !p.optional:
				found = append(found, limit{place: one})
			case one == place{s, p.joined}:
				found = append(found, limit{one, true})
			}
		}
		text := anyCompanyRe.ReplaceAllStringFunc(p.text, func(m string) string { return strings.Repeat(" ", len(m)) })
		for _, m := range companyIsRe.FindAllString(text, -1) {
			for _, one := range ownCompanyRe.FindAllStringSubmatch(m, -1) {
				if one[1] != "" {
					add(one[1])
					continue
				}
				// Without its table it is that of the only one that has it.
				before := len(found)
				for alias, table := range s.tables {
					if tables[table] {
						add(alias)
					}
				}
				if len(found) == before {
					add("")
				}
			}
		}
		if !orRe.MatchString(p.text) {
			for _, m := range personIsRe.FindAllStringSubmatch(text, -1) {
				add(m[1])
			}
		}
		for _, m := range comparedRe.FindAllStringSubmatch(text, -1) {
			if alias := m[1] + m[3]; strings.EqualFold(m[2]+m[4], "id") && s.table(alias) == "companies" {
				add(alias)
			}
		}
		for _, q := range s.inner {
			if q.at < p.start || q.at >= p.end {
				continue
			}
			before := s.text[:q.at]
			switch {
			case notRe.MatchString(before):
			case existsRe.MatchString(before):
				for _, inner := range q.scopes {
					for alias := range s.tables {
						if inner.reaches(place{s, alias}, false, tables) {
							add(alias)
						}
					}
				}
			case q.name(s.text) != "":
				if q.limited(tables) {
					add(q.name(s.text))
				}
			default:
				m := memberRe.FindStringSubmatch(before)
				if m != nil && (companyColumnRe.MatchString(m[2]) && companyOfWarehouseRe.MatchString(q.scopes[0].text) || q.limited(tables)) {
					add(m[1])
				}
			}
		}
	}
	for _, p := range s.parts() {
		if q := s.with(s.tables[p.joined]); q != nil && q.limited(tables) {
			found = append(found, limit{place{s, p.joined}, p.optional})
		}
	}
	return found
}

// limited says that all that a query returns is of a company.
func (q *query) limited(tables map[string]bool) bool {
	if q.asked { // WITH RECURSIVE: what it starts with decides
		return true
	}
	q.asked = true
	defer func() { q.asked = false }()
	return !slices.ContainsFunc(q.scopes, func(s *scope) bool {
		return !slices.ContainsFunc(s.listed(), func(one place) bool { return s.reaches(one, false, tables) })
	})
}

// listed are the places whose columns a scope returns.
func (s *scope) listed() []place {
	list := s.text
	if at := topLevel(filterRe, s.text); at != nil {
		list = s.text[:at[0]]
	}
	var found []place
	for _, m := range namedRe.FindAllStringSubmatch(list, -1) {
		if one, ok := s.find(m[1]); ok && one.in == s {
			found = append(found, one)
		}
	}
	if len(found) == 0 {
		found = append(found, place{s, s.first})
	}
	return found
}

// follows are the places of the scope around a query without which that returns nothing.
func (q *query) follows(around *scope) []place {
	var all []place
	for i, s := range q.scopes {
		links, here := s.links(false), map[place]bool{}
		for _, from := range s.listed() {
			near, _ := follow(from, links)
			for one := range near {
				here[one] = one.in == around
			}
		}
		if i == 0 {
			for one, ok := range here {
				if ok {
					all = append(all, one)
				}
			}
		}
		all = slices.DeleteFunc(all, func(one place) bool { return !here[one] })
	}
	return all
}

// follow goes along the links from a place: to those that have to be there with it, and to the last ones, which may be
// missing.
func follow(from place, links map[place][]link) (near, last map[place]bool) {
	near, last = map[place]bool{from: true}, map[place]bool{}
	for next := []place{from}; len(next) > 0; next = next[1:] {
		for _, one := range links[next[0]] {
			if one.last {
				last[one.to] = true
			} else if !near[one.to] {
				near[one.to] = true
				next = append(next, one.to)
			}
		}
	}
	return near, last
}

// reaches follows the links from a place to one that the scope, or with outer one around it, limits to a company.
func (s *scope) reaches(from place, outer bool, tables map[string]bool) bool {
	near, last := follow(from, s.links(outer))
	for at := s; at != nil; at = at.outer {
		if slices.ContainsFunc(at.limits(tables), func(one limit) bool { return near[one.place] || last[one.place] && !one.alone }) {
			return true
		}
		if !outer {
			break
		}
	}
	return false
}

// eachSaysWhose reports whether all the tables of a company in a scope are limited to one.
func (s *scope) eachSaysWhose(tables map[string]bool) bool {
	for alias, table := range s.tables {
		if tables[table] && !s.saysWhose(alias, tables) {
			return false
		}
	}
	return true
}

// saysWhose reports whether the rows of a table are limited to a company: its own is compared with a parameter, or that
// of something that has to be there with it, in the scope or in one around it.
func (s *scope) saysWhose(alias string, tables map[string]bool) bool {
	row, ok := s.find(alias)
	return ok && s.reaches(row, true, tables)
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
