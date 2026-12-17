package engine

// CollectRows reads every row through scan and closes rows. It takes the
// query's own error too, so a caller checks one error:
//
//	rows, err := q.QueryContext(ctx, query, args...)
//	widgets, err := engine.CollectRows(rows, err, scanWidget)
//
// scan takes a Row, so the same func also scans a QueryRowContext result.
// No rows gives an empty, non-nil slice.
func CollectRows[T any](rows Rows, err error, scan func(Row) (T, error)) ([]T, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
