package igor_test

import (
	"database/sql"
	"errors"
	"sync"
	"testing"
)

// Delete, Exec and CTE on the shared *Database must not change it: a concurrent query would
// inherit their table and conditions.
func TestSharedDatabaseIsNotChanged(t *testing.T) {
	user := createUser()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for _, change := range []func(){
		func() { _ = db.Delete(&Profile{Counter: 1 << 40}) },
		func() { _ = db.Exec("SELECT ?::int", 1) },
		func() {
			var n int
			_ = db.CTE("WITH c AS (SELECT ?::int AS n)", 1).Table("c").Select("n").Scan(&n)
		},
	} {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					change()
				}
			}
		})
	}
	for i := range 500 {
		var found User
		if e := db.First(&found, user.Counter); e != nil || found.Counter != user.Counter {
			t.Errorf("query %d: user %d, %v", i, found.Counter, e)
			break
		}
	}
	close(stop)
	wg.Wait()
	if e := db.Delete(&user); e != nil {
		t.Error(e)
	}
}

// A blank key, or a struct with only blank fields, must not match every row.
func TestBlankConditions(t *testing.T) {
	user := createUser()
	defer func() { _ = db.Delete(&user) }()
	var found User
	if e := db.First(&found, uint64(0)); !errors.Is(e, sql.ErrNoRows) {
		t.Errorf("First(0): user %d, %v", found.Counter, e)
	}
	if e := db.Where(&User{}).Scan(&found); !errors.Is(e, sql.ErrNoRows) {
		t.Errorf("Where(&User{}): user %d, %v", found.Counter, e)
	}
	if e := db.Delete(&User{}); e == nil {
		t.Error("Delete(&User{}) should fail")
	}
}

type many struct {
	ID int64 `igor:"primary_key"`
}

func (many) TableName() string {
	return "many"
}

func TestCountOver255(t *testing.T) {
	if e := db.Exec("DROP TABLE IF EXISTS many; CREATE TABLE many AS SELECT id::bigint FROM generate_series(1, 300) id"); e != nil {
		t.Fatal(e)
	}
	defer func() { _ = db.Exec("DROP TABLE many") }()
	var n uint64
	if e := db.Model(many{}).Count(&n); e != nil || n != 300 {
		t.Errorf("%d, %v: expected 300", n, e)
	}
	var small uint8
	if e := db.Model(many{}).Count(&small); e == nil {
		t.Errorf("300 in a uint8: %d, expected an error", small)
	}
}
