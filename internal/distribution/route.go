package distribution

import (
	"context"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// How the order of the stops of a load came about. It is only ever a suggestion: nobody looks at roads or traffic.
const (
	RouteAsAdded    = "" // the order in which the documents were put on the load
	RouteByDistance = "COORDINATES"
	RouteByArea     = "AREA"
	RouteByHand     = "HAND"
)

// spot is what is known about where something is.
type spot struct {
	Latitude, Longitude *float64
	Postcode, City      string
}

func (s spot) located() bool { return s.Latitude != nil && s.Longitude != nil }

func (s spot) area() bool { return s.Postcode != "" || s.City != "" }

var postcodeIn = regexp.MustCompile(`\b\d{5}\b`)

// postcodeOf finds the postcode in an address, the last number of five digits.
func postcodeOf(address string) string {
	found := postcodeIn.FindAllString(address, -1)
	if len(found) == 0 {
		return ""
	}
	return found[len(found)-1]
}

// kilometres is the distance between two places along the surface of the earth.
func kilometres(a, b spot) float64 {
	const radius, degree = 6371, math.Pi / 180
	lat1, lat2 := *a.Latitude*degree, *b.Latitude*degree
	north, east := math.Sin((lat2-lat1)/2), math.Sin((*b.Longitude-*a.Longitude)*degree/2)
	return 2 * radius * math.Asin(math.Min(1, math.Sqrt(north*north+math.Cos(lat1)*math.Cos(lat2)*east*east)))
}

// apart says how far two areas are from each other: the more digits postcodes have in common from the left, the nearer they
// are. Without two postcodes the city has to do. What is not known is the farthest.
func apart(a, b spot) float64 {
	if a.Postcode != "" && b.Postcode != "" {
		same := 0
		for same < min(len(a.Postcode), len(b.Postcode)) && a.Postcode[same] == b.Postcode[same] {
			same++
		}
		return float64(5 - same)
	}
	if a.City != "" && strings.EqualFold(a.City, b.City) {
		return 2
	}
	if !b.area() {
		return 9
	}
	return 6
}

// nearestNext puts places in an order: from where the vehicle is, always the nearest one that is left. It is quick and often
// good, but not the shortest way. With coordinates of all places it measures, otherwise it compares postcodes and cities;
// what it knows nothing about comes last. basis is empty when it knows nothing at all.
func nearestNext(from spot, places []spot) (order []int, basis string) {
	distance, basis := kilometres, RouteByDistance
	measured, anything := from.located(), false
	for _, place := range places {
		measured, anything = measured && place.located(), anything || place.area()
	}
	if !measured {
		if !anything {
			return nil, ""
		}
		distance, basis = apart, RouteByArea
	}
	left := make([]int, len(places))
	for i := range places {
		left[i] = i
	}
	for here := from; len(left) > 0; {
		next := 0
		for i := range left { // of two that are as near, the one that comes first now
			if distance(here, places[left[i]]) < distance(here, places[left[next]]) {
				next = i
			}
		}
		here, order = places[left[next]], append(order, left[next])
		left = append(left[:next], left[next+1:]...)
	}
	return order, basis
}

// Place is a customer or a warehouse where a load goes, or the warehouse that it leaves.
type Place struct {
	Key         string // as Waiting.Place
	Name        string
	Coordinates string // -6.595038, 106.816635; empty when nobody has said
	Postcode    string
	City        string
}

func (p Place) spot() spot {
	s := spot{Postcode: p.Postcode, City: p.City}
	if latitude, longitude, err := coordinatesOf(p.Coordinates); err == nil && p.Coordinates != "" {
		north, east := latitude.Float64(), longitude.Float64()
		s.Latitude, s.Longitude = &north, &east
	}
	return s
}

var errCoordinates = shared.NewValidationError("", "Tulis koordinat seperti di peta: -6.595038, 106.816635 / Write coordinates as a map gives them: -6.595038, 106.816635")

// coordinatesOf reads a latitude and a longitude.
func coordinatesOf(text string) (latitude, longitude fx.Decimal, err error) {
	parts := strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ' ' || r == ';' })
	if len(parts) != 2 {
		return latitude, longitude, errCoordinates
	}
	within := func(value fx.Decimal, limit string) bool {
		most := fx.MustDecimal(limit)
		return value.Cmp(most) <= 0 && value.Cmp(fx.Decimal{}.Sub(most)) >= 0
	}
	latitude, err = fx.ParseDecimal(parts[0])
	if err == nil {
		longitude, err = fx.ParseDecimal(parts[1])
	}
	if err != nil || !within(latitude, "90") || !within(longitude, "180") {
		return latitude, longitude, errCoordinates
	}
	return latitude.Round(6), longitude.Round(6), nil
}

// Places lists the warehouse of a load and then the places where it goes, in their order.
func (s *Loads) Places(ctx context.Context, company int64, l Load) ([]Place, error) {
	return placesOf(ctx, s.pool, company, l)
}

func placesOf(ctx context.Context, db querier, company int64, l Load) ([]Place, error) {
	keys := []string{"W" + strconv.FormatInt(l.FromID, 10)}
	for _, stop := range l.Stops() {
		keys = append(keys, stop.Documents[0].Place)
	}
	rows, err := db.Query(ctx, `SELECT x.key,x.name,COALESCE(TRIM_SCALE(p.latitude)||', '||TRIM_SCALE(p.longitude),''),x.postcode,x.city FROM (
			SELECT 'C'||c.id AS key,c.name,COALESCE(c.postal_code,'') AS postcode,COALESCE(c.city,'') AS city,c.id AS customer_id,NULL::bigint AS warehouse_id FROM customers c WHERE c.company_id=$1
			UNION ALL SELECT 'W'||w.id,w.name,w.address,'',NULL,w.id FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE b.company_id=$1) x
		LEFT JOIN delivery_places p ON p.company_id=$1 AND (p.customer_id=x.customer_id OR p.warehouse_id=x.warehouse_id)
		WHERE x.key=ANY($2) ORDER BY ARRAY_POSITION($2,x.key)`, company, keys)
	if err != nil {
		return nil, err
	}
	places, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Place])
	for i := range places {
		places[i].Postcode = postcodeOf(places[i].Postcode) // a warehouse has it in its address
	}
	return places, err
}

// SayWhere keeps the coordinates of places of a load, by their keys. An empty text takes them away.
func (s *Loads) SayWhere(ctx context.Context, by Actor, id int64, where map[string]string) error {
	return s.change(ctx, by, id, "", "located", []string{LoadPlanned}, func(ctx context.Context, tx pgx.Tx, l *Load) (map[string]any, error) {
		places, err := placesOf(ctx, tx, by.CompanyID, *l)
		if err != nil {
			return nil, err
		}
		var changed []string
		for _, place := range places {
			text, given := where[place.Key]
			if text = strings.TrimSpace(text); !given || text == place.Coordinates {
				continue
			}
			changed = append(changed, place.Name)
			kind, record := place.Key[:1], place.Key[1:]
			if _, err := tx.Exec(ctx, `DELETE FROM delivery_places WHERE company_id=$1 AND ($2='C' AND customer_id=$3::text::bigint OR $2='W' AND warehouse_id=$3::text::bigint)`, by.CompanyID, kind, record); err != nil {
				return nil, err
			}
			if text == "" {
				continue
			}
			latitude, longitude, err := coordinatesOf(text)
			if err != nil {
				return nil, &documentError{place.Name, err}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO delivery_places(company_id,customer_id,warehouse_id,latitude,longitude,updated_by) VALUES($1,CASE WHEN $2='C' THEN $3::text::bigint END,CASE WHEN $2='W' THEN $3::text::bigint END,$4::text::numeric,$5::text::numeric,$6)`,
				by.CompanyID, kind, record, latitude.String(), longitude.String(), by.UserID); err != nil {
				return nil, err
			}
		}
		return map[string]any{"goods": changed}, nil
	})
}

// Suggest puts the stops of a load in an order, always to the nearest one that is left. Somebody may change it afterwards.
func (s *Loads) Suggest(ctx context.Context, by Actor, id int64) error {
	return s.change(ctx, by, id, "", "suggested", []string{LoadPlanned}, func(ctx context.Context, tx pgx.Tx, l *Load) (map[string]any, error) {
		stops := l.Stops()
		if len(stops) < 2 {
			return nil, shared.NewValidationError("", "Muatan ini hanya punya satu tujuan / This load has one stop only")
		}
		places, err := placesOf(ctx, tx, by.CompanyID, *l)
		if err != nil {
			return nil, err
		}
		spots := make([]spot, len(places))
		for i, place := range places {
			spots[i] = place.spot()
		}
		order, basis := nearestNext(spots[0], spots[1:])
		if basis == "" {
			return nil, shared.NewValidationError("", "Letak tujuan ini belum diketahui; isi koordinat di bawah, atau kota atau kode pos pelanggan / Nothing is known about where these stops are; enter coordinates below, or the city or the postcode of the customers")
		}
		suggested, parties := make([]LoadStop, len(order)), make([]string, len(order))
		for i, stop := range order {
			suggested[i], parties[i] = stops[stop], stops[stop].Party
		}
		if err := renumber(ctx, tx, by.CompanyID, suggested, basis); err != nil {
			return nil, err
		}
		return map[string]any{"goods": parties}, nil
	})
}
