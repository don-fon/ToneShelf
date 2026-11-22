package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/pressly/goose/v3"
)

func init() {
	goose.AddNamedMigrationNoTxContext("019_volume_gain.go", func(ctx context.Context, db *sql.DB) error {
		return migrateVolumeLimit(ctx, db, 2)
	}, func(ctx context.Context, db *sql.DB) error {
		return migrateVolumeLimit(ctx, db, 1)
	})
}

// Foreign keys must be disabled before the rebuild transaction, or dropping
// tracks would cascade into its membership tables. Keep the original column
// order and recreate indexes/triggers, then validate all foreign keys.
func migrateVolumeLimit(ctx context.Context, db *sql.DB, limit int) (err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var definition string
	if err = conn.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type='table' AND name='tracks'`).Scan(&definition); err != nil {
		return err
	}
	target := fmt.Sprintf("CHECK(volume_ratio >= 0 AND volume_ratio <= %d)", limit)
	if strings.Contains(definition, target) {
		return nil
	} // Retry after schema commit but before goose's version write.
	previous := "CHECK(volume_ratio >= 0 AND volume_ratio <= 1)"
	if limit == 1 {
		previous = "CHECK(volume_ratio >= 0 AND volume_ratio <= 2)"
	}
	if strings.Count(definition, previous) != 1 {
		return errors.New("unexpected tracks volume constraint")
	}
	if _, err = conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		return err
	}
	defer func() {
		_, restoreErr := conn.ExecContext(context.Background(), `PRAGMA foreign_keys=ON`)
		err = errors.Join(err, restoreErr)
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT sql FROM sqlite_schema WHERE tbl_name='tracks' AND type IN ('index','trigger') AND sql IS NOT NULL`)
	if err != nil {
		return err
	}
	var dependents []string
	for rows.Next() {
		var ddl string
		if err = rows.Scan(&ddl); err != nil {
			rows.Close()
			return err
		}
		dependents = append(dependents, ddl)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	definition = strings.Replace(definition, previous, target, 1)
	definition = "CREATE TABLE tracks_volume_migration " + definition[strings.Index(definition, "("):]
	for _, statement := range append([]string{definition, `INSERT INTO tracks_volume_migration SELECT * FROM tracks`, `DROP TABLE tracks`, `ALTER TABLE tracks_volume_migration RENAME TO tracks`}, dependents...) {
		if _, err = tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	rows, err = tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return err
	}
	invalid := rows.Next()
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if invalid {
		return errors.New("foreign key check failed during volume migration")
	}
	return tx.Commit()
}
