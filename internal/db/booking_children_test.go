package db_test

import (
	"testing"

	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/dbtest"
)

// TestBookingChildren_areIndexed: every table that refers to a booking has an index that starts with
// that column. Without one, deleting a booking reads the whole table.
func TestBookingChildren_areIndexed(t *testing.T) {
	h := dbtest.Open(t)
	query := `SELECT m.name, EXISTS (
			SELECT 1 FROM pragma_index_list(m.name) i JOIN pragma_index_info(i.name) c
			WHERE i.partial = 0 AND c.seqno = 0 AND c.name = f."from")
		FROM sqlite_master m JOIN pragma_foreign_key_list(m.name) f
		WHERE m.type = 'table' AND f."table" = 'bookings'`
	if h.Dialect() == db.DialectPostgres {
		query = `SELECT c.conrelid::regclass::text, EXISTS (
				SELECT 1 FROM pg_index i
				WHERE i.indrelid = c.conrelid AND i.indpred IS NULL AND i.indisvalid AND i.indkey[0] = c.conkey[1])
			FROM pg_constraint c WHERE c.contype = 'f' AND c.confrelid = 'bookings'::regclass`
	}
	rows, err := h.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var table string
		var indexed bool
		if err := rows.Scan(&table, &indexed); err != nil {
			t.Fatal(err)
		}
		n++
		if !indexed {
			t.Errorf("%s has no index on its booking", table)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n < 5 {
		t.Errorf("%d tables refer to a booking; want at least 5", n)
	}
}
