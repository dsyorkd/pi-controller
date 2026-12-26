package models

import (
	"errors"
	"fmt"
	"reflect"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/sealed"
)

// Sealed values are bound to the row id of their table (nodes, clusters, join_requests). A migration that rebuilds one
// of those tables must carry id over unchanged, or its sealed values stop opening; TestSealedTablesKeepTheirRowID in
// the services package checks that id is the table's own row id.

// sealCol names one column that is kept sealed in the database and the model field that holds its plain value.
type sealCol struct {
	column string
	name   string // the Go field name
	field  *string
	kind   string        // the kind of replicated record the value travels in (sealed.KindNode, ...)
	key    func() string // the record's replication key: MAC address, cluster name, poll hash
}

// sealPending remembers a value that was swapped for its sealed form for the write, to put back afterwards.
type sealPending struct {
	col   sealCol
	plain string
	late  bool // the row had no id yet: the sealed value is written right after the insert
}

var errSealedWrite = errors.New("a secret column was written around the sealing hook: seal it with sealed.Seal for this row first")

// sealBeforeSave swaps each plain value for its sealed form while the row is written. Models hold plain values in
// memory; only the database sees the sealed text. A write that carries a plain secret by another route (a map or a
// second struct passed to Updates) is refused while sealing is on, so no path can leave plain text behind.
func sealBeforeSave(tx *gorm.DB, table string, id uint, cols []sealCol, unreadable bool) ([]sealPending, error) {
	local := sealed.Active()
	if !local && !sealed.FleetActive() {
		return nil, nil
	}
	if unreadable {
		// The stored value could not be opened when this row was read, so the model holds nothing for it: leave
		// the sealed text in the database as it is rather than blank it.
		for _, c := range cols {
			tx.Statement.Omit(c.column)
		}
		return nil, nil
	}
	if err := guardOtherDest(tx, cols); err != nil {
		return nil, err
	}
	if !destIsModel(tx) {
		return nil, nil // the values written come from a map or another struct, already checked above
	}
	var out []sealPending
	for _, c := range cols {
		v := *c.field
		if v == "" || sealed.IsSealed(v) {
			continue
		}
		if !local {
			// This node has no key of its own yet (a member that has not adopted the fleet's): the value is kept as an
			// envelope for the fleet, which it can open, and is sealed with the local key once that arrives.
			s, err := sealed.SealRecord(c.kind, c.column, c.key(), v)
			if err != nil {
				return nil, err
			}
			tx.Statement.SetColumn(c.column, s)
			out = append(out, sealPending{col: c, plain: v})
			continue
		}
		if id == 0 {
			tx.Statement.SetColumn(c.column, "")
			out = append(out, sealPending{col: c, plain: v, late: true})
			continue
		}
		s, err := sealed.Seal(table, c.column, id, v)
		if err != nil {
			return nil, err
		}
		tx.Statement.SetColumn(c.column, s)
		out = append(out, sealPending{col: c, plain: v})
	}
	return out, nil
}

// guardOtherDest refuses a write whose values come from a map or from a struct other than the model, when they carry
// a plain secret.
func guardOtherDest(tx *gorm.DB, cols []sealCol) error {
	switch d := tx.Statement.Dest.(type) {
	case map[string]interface{}:
		for _, c := range cols {
			if s, ok := d[c.column].(string); ok && s != "" && !sealed.IsSealed(s) {
				return fmt.Errorf("%w (%s)", errSealedWrite, c.column)
			}
		}
	default:
		dv := reflect.Indirect(reflect.ValueOf(tx.Statement.Dest))
		mv := reflect.Indirect(reflect.ValueOf(tx.Statement.Model))
		if !dv.IsValid() || !mv.IsValid() || dv.Kind() != reflect.Struct || dv.Type() != mv.Type() {
			return nil
		}
		if dv.CanAddr() && mv.CanAddr() && dv.Addr().Pointer() == mv.Addr().Pointer() {
			return nil // the model itself: its own hook seals it
		}
		for _, c := range cols {
			if s := dv.FieldByName(c.name).String(); s != "" && !sealed.IsSealed(s) {
				return fmt.Errorf("%w (%s)", errSealedWrite, c.column)
			}
		}
	}
	return nil
}

// sealAfterSave puts the plain values back into the model and seals the ones that had to wait for the row's id.
func sealAfterSave(tx *gorm.DB, table string, id uint, pend []sealPending) error {
	for _, p := range pend {
		if p.late {
			s, err := sealed.Seal(table, p.col.column, id, p.plain)
			if err != nil {
				return err
			}
			err = tx.Session(&gorm.Session{NewDB: true, SkipHooks: true}).Table(table).
				Where("id = ?", id).UpdateColumn(p.col.column, s).Error
			if err != nil {
				return err
			}
		}
		*p.col.field = p.plain
	}
	return nil
}

// sealAfterFind opens the sealed values of a row that was just read. A value that cannot be opened is never an empty
// string without a sign: reading one row by id returns the error; reading a list leaves the field empty, sets
// *unreadable on that row and logs which row and column, so one damaged value does not take the whole list down.
// Code that sends a secret must refuse a row with the flag set.
func sealAfterFind(tx *gorm.DB, table string, id uint, cols []sealCol, unreadable *bool) error {
	for _, c := range cols {
		plain, err := openStored(table, c, id)
		if err != nil {
			*c.field = ""
			if !readsAList(tx) {
				return err
			}
			*unreadable = true
			tx.Logger.Error(tx.Statement.Context, "sealed value cannot be opened: %s.%s row %d: %v", table, c.column, id, err)
			continue
		}
		*c.field = plain
	}
	return nil
}

// openStored opens what a column holds: a value sealed with the local key, an envelope that arrived in a replicated
// record, or plain text from before sealing.
func openStored(table string, c sealCol, id uint) (string, error) {
	if sealed.IsEnvelope(*c.field) {
		return sealed.OpenRecord(c.kind, c.column, c.key(), *c.field)
	}
	return sealed.Open(table, c.column, id, *c.field)
}

// RawSecret reads a sealed column exactly as it is stored, for a snapshot of a row whose value could not be opened:
// the envelope text is passed on unchanged rather than an empty value.
func RawSecret(db *gorm.DB, table, column string, id uint) (string, error) {
	var v string
	err := db.Table(table).Unscoped().Where("id = ?", id).Select(column).Scan(&v).Error
	return v, err
}

// readsAList reports whether the statement reads many rows into a slice.
func readsAList(tx *gorm.DB) bool {
	return reflect.Indirect(reflect.ValueOf(tx.Statement.Dest)).Kind() == reflect.Slice
}

// SealColumns replaces the plain values of the named columns in an update map with their sealed form for the given
// row, for writes that go around the model hooks (Updates with a map). Empty values stay empty.
func SealColumns(table string, id uint, cols map[string]interface{}, names ...string) error {
	for _, name := range names {
		v, ok := cols[name].(string)
		if !ok || v == "" || sealed.IsSealed(v) {
			continue
		}
		if !sealed.Active() && sealed.FleetActive() {
			return fmt.Errorf("%w (%s): this node has no key of its own yet", errSealedWrite, name)
		}
		s, err := sealed.Seal(table, name, id, v)
		if err != nil {
			return err
		}
		cols[name] = s
	}
	return nil
}

// destIsModel reports whether the statement writes the model's own fields (Create, Save), as opposed to values taken
// from a map or from another struct (Updates).
func destIsModel(tx *gorm.DB) bool {
	dv := reflect.Indirect(reflect.ValueOf(tx.Statement.Dest))
	mv := reflect.Indirect(reflect.ValueOf(tx.Statement.Model))
	if !dv.IsValid() || !mv.IsValid() || dv.Kind() != reflect.Struct || dv.Type() != mv.Type() {
		return false
	}
	return dv.CanAddr() && mv.CanAddr() && dv.Addr().Pointer() == mv.Addr().Pointer()
}
