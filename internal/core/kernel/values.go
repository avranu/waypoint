package kernel

import (
	"context"
	"database/sql"
	"time"
)

// Queryer is what a read and a write transaction share: the database, a
// connection or a transaction, so a helper can run in either.
type Queryer interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

// PtrTime is a nullable Unix-milliseconds column as a UTC time, nil for NULL.
func PtrTime(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := MillisToTime(n.Int64)
	return &t
}

// PtrInt is a nullable integer column as *int64, nil for NULL.
func PtrInt(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
}

// PtrStr is a nullable text column as *string, nil for NULL.
func PtrStr(n sql.NullString) *string {
	if !n.Valid {
		return nil
	}
	v := n.String
	return &v
}

// PtrFloat is a nullable float column as *float64, nil for NULL.
func PtrFloat(n sql.NullFloat64) *float64 {
	if !n.Valid {
		return nil
	}
	v := n.Float64
	return &v
}

// QueryIDs runs a query returning one integer column.
func QueryIDs(ctx context.Context, q Queryer, query string, args ...any) ([]int64, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
