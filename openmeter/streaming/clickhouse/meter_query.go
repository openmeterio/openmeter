package clickhouse

import (
	_ "embed"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/alpacahq/alpacadecimal"
	"github.com/huandu/go-sqlbuilder"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	meterpkg "github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
)

type NullDecimal struct {
	decimal.NullDecimal
}

func (v *NullDecimal) Scan(src any) error {
	err := v.NullDecimal.Scan(src)
	if err == nil {
		return nil
	}

	if d, ok := src.(decimal.Decimal); ok {
		v.Valid = true
		v.Decimal = d

		return nil
	}

	return err
}

type queryMeter struct {
	UniqueCountAt          []time.Time
	Database               string
	EventsTableName        string
	Namespace              string
	Meter                  meterpkg.Meter
	FilterCustomer         []streaming.Customer
	FilterSubject          []string
	FilterGroupBy          map[string]filter.FilterString
	FilterStoredAt         *filter.FilterTimeUnix
	From                   *time.Time
	To                     *time.Time
	GroupBy                []string
	WindowSize             *meterpkg.WindowSize
	WindowTimeZone         *time.Location
	QuerySettings          map[string]string
	EnablePrewhere         bool
	EnableDecimalPrecision bool
}

// from returns the from time for the query.
func (d *queryMeter) from() *time.Time {
	// If the query from time is set, use it
	from := d.From

	// If none of the from times are set, return nil
	if from == nil && d.Meter.EventFrom == nil {
		return nil
	}

	// If only the event from time is set, use it
	if from == nil && d.Meter.EventFrom != nil {
		return d.Meter.EventFrom
	}

	// If only the query from time is set, use it
	if from != nil && d.Meter.EventFrom == nil {
		return from
	}

	// If both the query from time and the event from time are set
	// use the query from time if it's after the event from time
	if from.After(*d.Meter.EventFrom) {
		return from
	}

	return d.Meter.EventFrom
}

// toCountRowSQL returns the SQL query for the estimated number of rows.
// This estimate is useful for query progress tracking.
// We only filter by columns that are in the ClickHouse table order.
func (d *queryMeter) toCountRowSQL() (string, []interface{}) {
	tableName := getTableName(d.Database, d.EventsTableName)

	query := sqlbuilder.ClickHouse.NewSelectBuilder()
	query.Select("count() AS total")
	query.From(tableName)

	// Where by ordered columns
	query = d.whereByOrderedColumns(query)

	sql, args := query.Build()

	return sql, args
}

// toSQL returns the SQL query for the meter query.
func (d *queryMeter) toSQL() (string, []interface{}, error) {
	if len(d.UniqueCountAt) > 0 && d.Meter.Aggregation != meterpkg.MeterAggregationUniqueCount {
		return "", nil, fmt.Errorf("distinct count boundaries require a UNIQUE_COUNT meter")
	}

	tableName := getTableName(d.Database, d.EventsTableName)
	getColumn := columnFactory(d.EventsTableName)
	timeColumn := getColumn("time")
	query := sqlbuilder.ClickHouse.NewSelectBuilder()

	var selectColumns, groupByColumns []string

	// Select windows if any
	groupByWindowSize := d.WindowSize != nil

	tz := "UTC"
	if d.WindowTimeZone != nil {
		tz = d.WindowTimeZone.String()
	}

	if groupByWindowSize {
		switch *d.WindowSize {
		case meterpkg.WindowSizeMinute:
			selectColumns = append(
				selectColumns,
				fmt.Sprintf("tumbleStart(%s, toIntervalMinute(1), '%s') AS windowstart", timeColumn, tz),
				fmt.Sprintf("tumbleEnd(%s, toIntervalMinute(1), '%s') AS windowend", timeColumn, tz),
			)

		case meterpkg.WindowSizeHour:
			selectColumns = append(
				selectColumns,
				fmt.Sprintf("tumbleStart(%s, toIntervalHour(1), '%s') AS windowstart", timeColumn, tz),
				fmt.Sprintf("tumbleEnd(%s, toIntervalHour(1), '%s') AS windowend", timeColumn, tz),
			)

		case meterpkg.WindowSizeDay:
			selectColumns = append(
				selectColumns,
				fmt.Sprintf("tumbleStart(%s, toIntervalDay(1), '%s') AS windowstart", timeColumn, tz),
				"windowstart + toIntervalDay(1) AS windowend",
			)

		case meterpkg.WindowSizeMonth:
			selectColumns = append(
				selectColumns,
				// We need to convert the tumbleStart and tumbleEnd to DateTime, as otherwise we got a Date type. Given
				// we are scanning the result into a time.Time, we will end up with the correct date in UTC. In case the timezone
				// is not UTC, the returned values will be offset by the timezone difference.
				//
				// e.g.:
				//  if timezone is Europe/Budapest, then if we are not casting to DateTime, then:
				// 	 tumbleStart will return 2025-01-01 which will become 2025-01-01 00:00:00 in UTC
				//   this is wrong, as in CET this is 2024-12-31 23:00:00
				//  if we are casting to DateTime, then:
				// 	 tumbleStart will return 2025-01-01 00:00:00 in Europe/Budapest

				// Other queries are not affected by this, as for anything < Month, the result is always a DateTime (most probably due to
				// DST changes).
				fmt.Sprintf("toDateTime(tumbleStart(%s, toIntervalMonth(1), '%s'), '%s') AS windowstart", timeColumn, tz, tz),
				fmt.Sprintf("toDateTime(tumbleEnd(%s, toIntervalMonth(1), '%s'), '%s') AS windowend", timeColumn, tz, tz),
			)

		default:
			return "", nil, models.NewGenericValidationError(
				fmt.Errorf("invalid window size type: %s", *d.WindowSize),
			)
		}

		groupByColumns = append(groupByColumns, "windowstart", "windowend")
	} else {
		// TODO: remove this when we don't round to the nearest minute anymore
		// We round them to the nearest minute to ensure the result is the same as with
		// streaming connector using materialized views with per minute windows
		selectColumn := fmt.Sprintf("tumbleStart(min(%s), toIntervalMinute(1)) AS windowstart, tumbleEnd(max(%s), toIntervalMinute(1)) AS windowend", timeColumn, timeColumn)
		selectColumns = append(selectColumns, selectColumn)
	}

	// Select Value
	sqlAggregation := ""
	switch d.Meter.Aggregation {
	case meterpkg.MeterAggregationSum:
		sqlAggregation = "sum"
	case meterpkg.MeterAggregationAvg:
		sqlAggregation = "avg"
	case meterpkg.MeterAggregationMin:
		sqlAggregation = "min"
	case meterpkg.MeterAggregationMax:
		sqlAggregation = "max"
	case meterpkg.MeterAggregationUniqueCount:
		// Use the uniqExact function if you absolutely need an exact result.
		// See: https://clickhouse.com/docs/sql-reference/aggregate-functions/reference/uniqexact
		sqlAggregation = "uniqExact"
	case meterpkg.MeterAggregationCount:
		sqlAggregation = "count"
	case meterpkg.MeterAggregationLatest:
		sqlAggregation = "argMax"
	default:
		return "", []interface{}{}, models.NewGenericValidationError(
			fmt.Errorf("invalid aggregation type: %s", d.Meter.Aggregation),
		)
	}

	switch d.Meter.Aggregation {
	case meterpkg.MeterAggregationCount:
		selectColumns = append(selectColumns, fmt.Sprintf("%s(*) AS value", sqlAggregation))
	case meterpkg.MeterAggregationUniqueCount:
		// JSON_VALUE returns an empty string both for a missing JSON Path and for a present
		// empty string, and the literal 'null' for a JSON null. Use JSON_EXISTS to map only a
		// missing path (and JSON null) to NULL, so uniqExact ignores events without a value but
		// still counts a present empty string.
		value := fmt.Sprintf("if(JSON_EXISTS(%s, %s), nullIf(JSON_VALUE(%s, %s), 'null'), NULL)", getColumn("data"), query.Var(*d.Meter.ValueProperty), getColumn("data"), query.Var(*d.Meter.ValueProperty))
		if len(d.UniqueCountAt) > 0 {
			selectColumns = []string{value + " AS distinct_value", "min(" + timeColumn + ") AS first_seen"}
			groupByColumns = []string{"distinct_value"}
		} else {
			selectColumns = append(selectColumns, fmt.Sprintf("%s(%s) AS value", sqlAggregation, value))
		}
	case meterpkg.MeterAggregationLatest:
		if d.EnableDecimalPrecision {
			selectColumns = append(selectColumns, fmt.Sprintf("%s(toDecimal128OrNull(nullIf(JSON_VALUE(%s, %s), 'null'), 19), %s) AS value", sqlAggregation, getColumn("data"), query.Var(*d.Meter.ValueProperty), timeColumn))
		} else {
			selectColumns = append(selectColumns, fmt.Sprintf("%s(ifNotFinite(toFloat64OrNull(JSON_VALUE(%s, %s)), null), %s) AS value", sqlAggregation, getColumn("data"), query.Var(*d.Meter.ValueProperty), timeColumn))
		}
	default:
		if d.EnableDecimalPrecision {
			selectColumns = append(selectColumns, fmt.Sprintf("%s(toDecimal128OrNull(nullIf(JSON_VALUE(%s, %s), 'null'), 19)) AS value", sqlAggregation, getColumn("data"), query.Var(*d.Meter.ValueProperty)))
		} else {
			// JSON_VALUE returns an empty string if the JSON Path is not found. With toFloat64OrNull we convert it to NULL so the aggregation function can handle it properly.
			selectColumns = append(selectColumns, fmt.Sprintf("%s(ifNotFinite(toFloat64OrNull(JSON_VALUE(%s, %s)), null)) AS value", sqlAggregation, getColumn("data"), query.Var(*d.Meter.ValueProperty)))
		}
	}

	for _, groupByKey := range d.GroupBy {
		// Subject is a special case as it's a top level column
		if groupByKey == "subject" {
			selectColumns = append(selectColumns, getColumn("subject"))
			groupByColumns = append(groupByColumns, "subject")

			continue
		}

		// Customer ID is a special case as it's a top level column
		if groupByKey == "customer_id" {
			groupByColumns = append(groupByColumns, "customer_id")
			continue
		}

		// Group by columns need to be parsed from the JSON data
		groupByColumn := sqlbuilder.Escape(groupByKey)
		groupByJSONPath := query.Var(d.Meter.GroupBy[groupByKey])
		selectColumn := fmt.Sprintf("JSON_VALUE(%s, %s) as %s", getColumn("data"), groupByJSONPath, groupByColumn)

		selectColumns = append(selectColumns, selectColumn)
		groupByColumns = append(groupByColumns, groupByColumn)
	}

	query.Select(selectColumns...)
	query.From(tableName)

	// Select customer id column if it's in the group by
	if slices.Contains(d.GroupBy, "customer_id") {
		query = selectCustomerIdColumn(d.EventsTableName, d.FilterCustomer, query)
	}

	// Where by ordered columns, going into prewhere clause
	query = d.whereByOrderedColumns(query)

	var sqlBeforeApplyingDataWheres string

	// Where by columns not in the order of the event table, going into where clause
	if len(d.FilterGroupBy) > 0 {
		// If prewhere is enabled, we take a copy of the query to build the prewhere clause
		if d.EnablePrewhere {
			sqlBeforeApplyingDataWheres, _ = query.Build()
		}

		// We sort the group by s to ensure the query is deterministic
		groupByKeys := make([]string, 0, len(d.FilterGroupBy))
		for k := range d.FilterGroupBy {
			groupByKeys = append(groupByKeys, k)
		}

		sort.Strings(groupByKeys)

		dataColumn := getColumn("data")

		for _, groupByKey := range groupByKeys {
			if _, ok := d.Meter.GroupBy[groupByKey]; !ok {
				return "", nil, models.NewGenericValidationError(
					fmt.Errorf("meter does not have group by: %s", groupByKey),
				)
			}

			groupByJSONPath := d.Meter.GroupBy[groupByKey]
			filterString := d.FilterGroupBy[groupByKey]

			// Skip empty filters
			if filterString.IsEmpty() {
				continue
			}

			// Validate the filter
			if err := filterString.Validate(); err != nil {
				return "", nil, models.NewGenericValidationError(
					fmt.Errorf("invalid filter for group by %s: %w", groupByKey, err),
				)
			}

			// Determine the column expression. Build the JSON_VALUE call as a nested
			// builder so both the JSONPath and filter values remain query parameters.
			column := sqlbuilder.Buildf("JSON_VALUE(%s, %v)", sqlbuilder.Raw(dataColumn), groupByJSONPath)

			// Subject is a special case
			if groupByKey == "subject" {
				column = sqlbuilder.Buildf("%s", sqlbuilder.Raw("subject"))
			}

			// Customer ID is a special case
			if groupByKey == "customer_id" {
				column = sqlbuilder.Buildf("%s", sqlbuilder.Raw("customer_id"))
			}

			whereExpr := stringFilterWhereExpr(column, filterString)
			if whereExpr != nil {
				query = query.Where(query.Var(whereExpr))
			}
		}
	}

	if d.FilterStoredAt != nil && !d.FilterStoredAt.IsEmpty() {
		whereExpr := d.FilterStoredAt.SelectWhereExpr(getColumn("stored_at"), query)
		query = query.Where(whereExpr)
	}

	// Group by
	query = query.GroupBy(groupByColumns...)

	// Order by
	if groupByWindowSize {
		query = query.OrderBy("windowstart")
	}

	settings := []string{}
	sql, args := query.Build()

	// Move wheres to prewhere if enabled and there are non prewhere filters
	if d.EnablePrewhere && sqlBeforeApplyingDataWheres != "" {
		settings = append(settings, "optimize_move_to_prewhere = 1")
		settings = append(settings, "allow_reorder_prewhere_conditions = 1")

		sqlParts := strings.Split(sql, sqlBeforeApplyingDataWheres)
		sqlAfter := sqlParts[1]

		if strings.HasPrefix(sqlAfter, " AND") {
			sqlAfter = strings.Replace(sqlAfter, "AND", "WHERE", 1)
		}

		sqlBeforeApplyingDataWheres = strings.Replace(sqlBeforeApplyingDataWheres, "WHERE", "PREWHERE", 1)
		sql = fmt.Sprintf("%s%s", sqlBeforeApplyingDataWheres, sqlAfter)
	}

	if len(d.UniqueCountAt) > 0 {
		// Each distinct value contributes once, at its first event. Ordering a
		// boundary before events at the same second keeps the upper bound exclusive.
		sql = `SELECT toDateTime(at, 'UTC') AS windowstart, windowstart AS windowend, total AS value
FROM (
	SELECT at, boundary, sum(new_values) OVER (ORDER BY at, boundary DESC ROWS UNBOUNDED PRECEDING) AS total
	FROM (
		SELECT toInt64(toUnixTimestamp(first_seen)) AS at, 0 AS boundary, count() AS new_values
		FROM (` + sql + `) WHERE isNotNull(distinct_value) GROUP BY at
		UNION ALL
		SELECT arrayJoin(?) AS at, 1 AS boundary, toUInt64(0) AS new_values
	)
) WHERE boundary = 1 ORDER BY at`
		bounds := make([]int64, len(d.UniqueCountAt))
		for i, at := range d.UniqueCountAt {
			bounds[i] = at.Unix()
		}

		args = append(args, bounds)
	}

	// Add settings
	for key, value := range d.QuerySettings {
		settings = append(settings, fmt.Sprintf("%s = %s", key, value))
	}

	if len(settings) > 0 {
		sql = sql + fmt.Sprintf(" SETTINGS %s", strings.Join(settings, ", "))
	}

	return sql, args, nil
}

// stringFilterWhereExpr builds a string filter around a SQL expression while
// preserving parameters owned by that expression. FilterString.SelectWhereExpr
// accepts a raw field string, which cannot carry a nested JSONPath parameter.
func stringFilterWhereExpr(field sqlbuilder.Builder, f filter.FilterString) sqlbuilder.Builder {
	switch {
	case f.Eq != nil:
		return sqlbuilder.Buildf("%v = %v", field, *f.Eq)
	case f.Ne != nil:
		return sqlbuilder.Buildf("%v <> %v", field, *f.Ne)
	case f.Exists != nil:
		if *f.Exists {
			return sqlbuilder.Buildf("%v IS NOT NULL", field)
		}

		return sqlbuilder.Buildf("%v IS NULL", field)
	case f.In != nil:
		return sqlbuilder.Buildf("%v IN (%v)", field, *f.In)
	case f.Nin != nil:
		return sqlbuilder.Buildf("%v NOT IN (%v)", field, *f.Nin)
	case f.Like != nil:
		return sqlbuilder.Buildf("%v LIKE %v", field, *f.Like)
	case f.Nlike != nil:
		return sqlbuilder.Buildf("%v NOT LIKE %v", field, *f.Nlike)
	case f.Ilike != nil:
		return sqlbuilder.Buildf("LOWER(%v) LIKE LOWER(%v)", field, *f.Ilike)
	case f.Nilike != nil:
		return sqlbuilder.Buildf("LOWER(%v) NOT LIKE LOWER(%v)", field, *f.Nilike)
	case f.Contains != nil:
		return sqlbuilder.Buildf("LOWER(%v) LIKE LOWER(%v)", field, filter.ContainsPattern(*f.Contains))
	case f.Ncontains != nil:
		return sqlbuilder.Buildf("LOWER(%v) NOT LIKE LOWER(%v)", field, filter.ContainsPattern(*f.Ncontains))
	case f.Gt != nil:
		return sqlbuilder.Buildf("%v > %v", field, *f.Gt)
	case f.Gte != nil:
		return sqlbuilder.Buildf("%v >= %v", field, *f.Gte)
	case f.Lt != nil:
		return sqlbuilder.Buildf("%v < %v", field, *f.Lt)
	case f.Lte != nil:
		return sqlbuilder.Buildf("%v <= %v", field, *f.Lte)
	case f.And != nil:
		return joinStringFilterWhereExprs(field, *f.And, " AND ")
	case f.Or != nil:
		return joinStringFilterWhereExprs(field, *f.Or, " OR ")
	default:
		return nil
	}
}

func joinStringFilterWhereExprs(field sqlbuilder.Builder, filters []filter.FilterString, separator string) sqlbuilder.Builder {
	args := make([]any, 0, len(filters))
	for _, filter := range filters {
		if expr := stringFilterWhereExpr(field, filter); expr != nil {
			args = append(args, expr)
		}
	}

	if len(args) == 0 {
		return nil
	}

	format := "(" + strings.Join(lo.RepeatBy(len(args), func(_ int) string { return "%v" }), separator) + ")"

	return sqlbuilder.Buildf(format, args...)
}

// whereByOrderedColumns applies the where clause to the query for columns that are ordered by the event table.
// The event table is ordered by namespace, type, subject, time.
func (d *queryMeter) whereByOrderedColumns(query *sqlbuilder.SelectBuilder) *sqlbuilder.SelectBuilder {
	getColumn := columnFactory(d.EventsTableName)

	query.Where(query.Equal(getColumn("namespace"), d.Namespace))
	query.Where(query.Equal(getColumn("type"), d.Meter.EventType))
	query = customersWhere(d.EventsTableName, d.FilterCustomer, query)
	query = subjectWhere(d.EventsTableName, d.FilterSubject, query)
	query = d.timeWhere(query)

	return query
}

// timeWhere applies the time filter to the query.
func (d *queryMeter) timeWhere(query *sqlbuilder.SelectBuilder) *sqlbuilder.SelectBuilder {
	getColumn := columnFactory(d.EventsTableName)
	timeColumn := getColumn("time")

	from := d.from()

	if from != nil {
		query = query.Where(query.GreaterEqualThan(timeColumn, from.Unix()))
	}

	if d.To != nil {
		query = query.Where(query.LessThan(timeColumn, d.To.Unix()))
	}

	return query
}

// scanRows scans the rows from the query and returns a list of meter query rows.
func (queryMeter queryMeter) scanRows(rows driver.Rows) ([]meterpkg.MeterQueryRow, error) {
	values := []meterpkg.MeterQueryRow{}

	// Get the columns from the query
	columns := rows.Columns()

	if columns[0] != "windowstart" {
		return values, fmt.Errorf("first column is not windowstart")
	}

	if columns[1] != "windowend" {
		return values, fmt.Errorf("second column is not windowend")
	}

	if columns[2] != "value" {
		return values, fmt.Errorf("third column is not value")
	}

	// Scan the rows
	for rows.Next() {
		row := meterpkg.MeterQueryRow{
			GroupBy: map[string]*string{},
		}

		var value NullDecimal
		args := []interface{}{&row.WindowStart, &row.WindowEnd, &value}
		argCount := len(args)

		if len(columns) > argCount {
			for range columns[argCount:] {
				args = append(args, lo.ToPtr(""))
			}
		}

		if err := rows.Scan(args...); err != nil {
			return values, fmt.Errorf("query meter view row scan: %w", err)
		}

		if !value.Valid {
			continue
		}

		row.ValueDecimal = alpacadecimal.NewFromDecimal(value.Decimal)
		row.Value = row.ValueDecimal.InexactFloat64()

		if math.IsNaN(row.Value) {
			return values, fmt.Errorf("value is NaN")
		}

		if math.IsInf(row.Value, 0) {
			return values, fmt.Errorf("value is infinite")
		}

		for i, column := range columns[argCount:] {
			if s, ok := args[i+argCount].(*string); ok {
				// Subject is a top level field
				if column == "subject" {
					row.Subject = s
					continue
				}

				// Customer ID is a top level field
				if column == "customer_id" {
					row.CustomerID = s
					continue
				}

				// Consistency check
				if !slices.Contains(queryMeter.GroupBy, column) {
					return values, fmt.Errorf("column %s is not a valid group by", column)
				}

				row.GroupBy[column] = s
			}
		}

		values = append(values, row)
	}

	err := rows.Err()
	if err != nil {
		return values, fmt.Errorf("rows error: %w", err)
	}

	return values, nil
}
