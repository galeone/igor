package igor_test

import (
	"reflect"
	"testing"
)

type pair struct {
	ID int64 `igor:"primary_key"`
	A  int64
	B  int64
	C  int64
}

func (pair) TableName() string {
	return "pairs"
}

// The conditions, the fields and the CTE can be added in any order and mixed: every placeholder
// has its own value.
func TestParametersOrder(t *testing.T) {
	reset := func() {
		t.Helper()
		if e := db.Exec(`DROP TABLE IF EXISTS pairs; CREATE TABLE pairs(id bigint PRIMARY KEY, a bigint NOT NULL, b bigint NOT NULL, c bigint NOT NULL);
			INSERT INTO pairs VALUES (1, 10, 20, 30), (2, 20, 10, 30), (3, 30, 20, 10), (4, 10, 30, 20)`); e != nil {
			t.Fatal(e)
		}
	}
	reset()
	defer func() { _ = db.Exec("DROP TABLE pairs") }()

	ids := map[string]struct {
		query func() ([]int64, error)
		want  []int64
	}{
		"text, struct, text": {func() (ids []int64, e error) {
			e = db.Model(pair{}).Where("a = ?", 10).Where(&pair{B: 20}).Where("c = ?", 30).Pluck("id", &ids)
			return
		}, []int64{1}},
		"struct, text": {func() (ids []int64, e error) {
			e = db.Model(pair{}).Where(&pair{A: 20}).Where("b = ?", 10).Pluck("id", &ids)
			return
		}, []int64{2}},
		"struct with two fields, text with a slice": {func() (ids []int64, e error) {
			e = db.Model(pair{}).Where(&pair{A: 10, B: 30}).Where("c IN (?) AND id = ?", []int64{20, 99}, 4).Pluck("id", &ids)
			return
		}, []int64{4}},
		"Where, then Select": {func() (ids []int64, e error) {
			e = db.Model(pair{}).Where("a = ?", 30).Select("id + ?::bigint", 100).Scan(&ids)
			return
		}, []int64{103}},
		"CTE, struct, text": {func() (ids []int64, e error) {
			e = db.CTE("WITH wanted AS (SELECT ?::bigint AS n)", 20).Model(pair{}).Where(&pair{A: 10}).
				Where("b IN (SELECT n FROM wanted) AND c = ?", 30).Pluck("id", &ids)
			return
		}, []int64{1}},
		"column and value": {func() (ids []int64, e error) {
			e = db.Model(pair{}).Where("a", 10).Where("b = ?", 30).Pluck("id", &ids)
			return
		}, []int64{4}},
		"text without parameters": {func() (ids []int64, e error) {
			e = db.Model(pair{}).Where("a > b").Where(&pair{C: 30}).Pluck("id", &ids)
			return
		}, []int64{2}},
	}
	for name, test := range ids {
		if got, e := test.query(); e != nil || !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: got %v, %v, want %v", name, got, e, test.want)
		}
	}

	row := func(id int64) (p pair) {
		t.Helper()
		if e := db.First(&p, id); e != nil {
			t.Fatalf("First(%d): %s", id, e)
		}
		return
	}
	// 50 and 60 are set, 1 and 10 are searched
	if e := db.Where("a = ?", 10).Updates(&pair{ID: 1, B: 50, C: 60}); e != nil {
		t.Errorf("text, Updates: %s", e)
	}
	if got := row(1); got != (pair{1, 10, 50, 60}) {
		t.Errorf("text, Updates: got %+v", got)
	}
	if got := row(4); got != (pair{4, 10, 30, 20}) {
		t.Errorf("text, Updates changed another row: %+v", got)
	}

	reset()
	if e := db.Where(&pair{A: 10}).Where("b = ?", 20).Delete(pair{}); e != nil {
		t.Errorf("struct, text, Delete: %s", e)
	}
	var left []int64
	if e := db.Model(pair{}).Order("id").Pluck("id", &left); e != nil || !reflect.DeepEqual(left, []int64{2, 3, 4}) {
		t.Errorf("struct, text, Delete: left %v, %v", left, e)
	}
}
