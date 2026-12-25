/*
Copyright 2016-2023 Paolo Galeone. All right reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package igor is an abstraction layer for PostgreSQL with a gorm like syntax.
//
// You should use igor when your DBMS is PostgreSQL and you want to place an abstraction layer on top of it and do CRUD operations in a smart, easy, secure and fast way.
//
// What igor does:
//   - Always uses prepared statements: no sql injection and good performance.
//   - Supports transactions
//   - Uses a GORM like syntax
//   - Uses the same logic in insertion and update: handle default values in a coherent manner
//   - Uses GORM models and conventions (partially, see [Differences](#differences))
//   - Exploits PostgreSQL `RETURNING` statement to update models fields with the updated values (even when changed on db side; e.g. when having a default value)
//   - Automatically handle reserved keywords when used as a table name or fields. Does not quote every field (that's not recommended) but only the ones conflicting with a reserved keyword.
//
// What igor is not:
//
//   - An ORM (and thus a complete GORM replacement):
//   - Does not support associations
//   - Does not support callbacks
//   - Does not have any specific method for data migration and DDL operations
//   - Does not support soft delete
package igor

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/lib/pq"
)

// Connect opens the connection to PostgreSQL using connectionString
func Connect(connectionString string) (*Database, error) {
	var e error
	db := new(Database)
	if db.db, e = sql.Open("postgres", connectionString); e != nil {
		return nil, e
	}

	// Ping the database to see if the connection is real
	if e = db.DB().Ping(); e != nil {
		return nil, errors.New("Connection failed. Unable to ping the DB: " + e.Error())
	}

	db.notifier = &notifier{connectionString: connectionString}
	db.clear()
	return db, nil
}

// Wrap wraps a sql.DB connection to an igor.Database
func Wrap(connection *sql.DB) (*Database, error) {
	if connection == nil {
		return nil, errors.New("Wrap: database connection is nil")
	}
	var e error
	db := new(Database)

	// Ping the database to see if the connection is real
	if e = connection.Ping(); e != nil {
		return nil, errors.New("Connection failed. Unable to ping the DB: " + e.Error())
	}

	db.db = connection
	db.notifier = &notifier{}

	db.clear()
	return db, nil
}

// Log sets the query logger
func (db *Database) Log(logger *log.Logger) *Database {
	db.logger = logger
	return db
}

// Model sets the table name for the current query
func (db *Database) Model(model DBModel) *Database {
	db = db.clone()
	tableSQL := handleIdentifier(model.TableName())
	if !slices.Contains(db.tables, tableSQL) {
		db.tables = append(db.tables, tableSQL)
	}
	if !slices.Contains(db.models, model) {
		db.models = append(db.models, model)
	}

	return db
}

// Joins append the join string to the current model
func (db *Database) Joins(joins string) *Database {
	db = db.clone()
	db.joinTables = append(db.joinTables, joins)
	// we can't infer model from the join string (can contain everything)
	return db
}

// Table appends the table string to FROM. It has the same behavior of Model, but
// passing the table name directly as a string
func (db *Database) Table(table string) *Database {
	db = db.clone()
	tableSQL := handleIdentifier(table)
	if !slices.Contains(db.tables, tableSQL) {
		db.tables = append(db.tables, tableSQL)
	}
	return db
}

// Select sets the fields to retrieve. Appends fields to SELECT
func (db *Database) Select(fields string, args ...any) *Database {
	db = db.clone()
	db.selectFields += db.replaceMarks(fields)
	db.cteSelectValues = append(db.cteSelectValues, args...)
	return db
}

// CTE defines a Common Table Expression. Parameters are allowed
func (db *Database) CTE(cte string, args ...any) *Database {
	db = db.clone()
	db.clear() // clear everything, since CTE is the first statement
	db.cte += db.replaceMarks(cte)

	for _, value := range args {
		var pqVal any
		if reflect.ValueOf(value).Kind() == reflect.Slice {
			pqVal = pq.Array(value)
		} else {
			pqVal = value
		}
		db.cteSelectValues = append(db.cteSelectValues, pqVal)
	}
	return db
}

// Delete executes DELETE FROM value.TableName where .Where()
// Calling .Where is mandatory. You can pass a nil pointer to value if you just set
// the table name with Model.
func (db *Database) Delete(value DBModel) error {
	// never change the receiver: other goroutines may be cloning it
	db = db.clone()
	// if Model has been called, skip table name inference procedure
	if len(db.tables) == 0 {
		db.tables = append(db.tables, handleIdentifier(value.TableName()))
		db.models = append(db.models, value)
	}

	// If where is empty, try to infer a primary key by value
	// otherwise buildDelete panics (where is mandatory)
	db = db.Where(value)
	var deleteQuery *string
	var err error
	if deleteQuery, err = db.buildDelete(); err != nil {
		return err
	}

	// Compile query
	var stmt *sql.Stmt
	if stmt, err = db.db.Prepare(*deleteQuery); err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	// Pass query parameters and executes the query
	var r sql.Result
	if r, err = stmt.Exec(db.whereValues...); err != nil {
		return err
	}

	var count int64
	if count, err = r.RowsAffected(); err != nil {
		return nil
	}
	if count == 0 {
		return errors.New("no rows have been deleted. Check that the passed value exists")
	}

	// Clear fields of value after delete, because the object no more exists
	if reflect.TypeOf(value).Kind() == reflect.Pointer {
		val := reflect.ValueOf(value).Elem()
		val.Set(reflect.Zero(val.Type()))
	}

	return nil
}

// Updates looks for non blank fields in value, extract its value and generate the
// UPDATE value.TableName() SET <field_name> = <value> query part.
// It handles default values when the field is empty.
func (db *Database) Updates(value DBModel) error {
	defer func() {
		if db.rawRows != nil {
			_ = db.rawRows.Close()
		}
	}()
	// Build where condition for update
	clone := db.Where(value)
	return clone.commonCreateUpdate(value, clone.buildUpdate)
}

// Create creates a new row into the Database, of type value and with its fields
func (db *Database) Create(value DBModel) error {
	defer func() {
		if db.rawRows != nil {
			_ = db.rawRows.Close()
		}
	}()
	db = db.clone()
	return db.commonCreateUpdate(value, db.buildCreate)
}

// Pluck fills the slice with the query result.
// *Executes the query* (calls Scan internally).
// Panics if slice is not a slice or the query is not well formulated
func (db *Database) Pluck(column string, slice any) error {
	dest := reflect.Indirect(reflect.ValueOf(slice))
	if dest.Kind() != reflect.Slice {
		db.panicLog(fmt.Sprintf("slice should be a slice, not %s\n", dest.Kind()))
	}

	db = db.Select(column)
	return db.Scan(slice)
}

// Count sets the query result to be count(<primary_key column of the selected model>) and scan the result into value.
// *It executes the query* (calls Scan internally).
// value is a pointer to an integer of any size: Count returns an error if the result does not fit.
// It panics if the query is not well formulated.
func (db *Database) Count(value any) error {
	key, _ := primaryKey(db.models[0])
	if key != "" {
		db = db.Select("count(" + handleIdentifier(key) + ")")
	} else {
		db = db.Select("count(*)")
	}
	return db.Scan(value)
}

// First Scans the result of the selection query of type model using the specified id
// Panics if key is not compatible with the primary key filed type or if the query formulation fails
func (db *Database) First(dest DBModel, key any) error {
	modelKey, _ := primaryKey(dest)
	// Create a copy of dest, in order to do not set any field (the primary key)
	// in case of empty results from Scan
	destIndirect := reflect.Indirect(reflect.ValueOf(dest))

	destCopy := reflect.New(destIndirect.Type()).Elem()
	destCopy.Set(destIndirect)

	destCopy.FieldByName(modelKey).Set(reflect.Indirect(reflect.ValueOf(key)))

	// not Where(struct), that ignores a blank primary key: First(dest, 0) would return any row
	column := handleIdentifier(dest.TableName()) + "." + handleIdentifier(modelKey)
	return db.Model(dest).Where(column+" = ?", destCopy.FieldByName(modelKey).Interface()).Scan(dest)
}

// Scan build the SELECT query and scans the query result query into dest.
// Panics if scan fails or the query fail
func (db *Database) Scan(dest ...any) error {
	db = db.clone()
	ld := len(dest)
	if ld == 0 {
		return errors.New("required at least one parameter to Scan method")
	}

	var err error
	var rows *sql.Rows
	destIndirect := reflect.Indirect(reflect.ValueOf(dest[0]))
	if db.rawRows == nil {
		// Compile query
		var stmt *sql.Stmt
		// If the destination is a struct (or a slice of struct)
		// select should select only exported sql fields in the order declared in the struct
		// This thing should go only if the user does not selected with `.Select` the fields to export
		// Thus only if db.selectFields == ""
		if db.selectFields == "" {
			if ld == 1 { // if is a struct or a slice of struct
				switch destIndirect.Kind() {
				case reflect.Struct:
					db.selectFields = strings.Join(getSQLFields(destIndirect.Interface().(DBModel)), ",")
				case reflect.Slice:
					// handle slice of structs and slice of pointers to struct
					sliceType := destIndirect.Type().Elem()
					if sliceType.Kind() == reflect.Pointer {
						return errors.New("do not use a slice of pointers. Use a slice of real values. E.g. use []int instead of []*int")
					}
					if sliceType.Kind() == reflect.Struct {
						db.selectFields = strings.Join(getSQLFields(reflect.Indirect(reflect.New(sliceType)).Interface().(DBModel)), ",")
					} else {
						panic(sliceType)
					}
				case reflect.Invalid:
					fallthrough
				default:
					panic("Remember to initialize the scan arguments with make() when using pointers")
				}
			}
		}

		if stmt, err = db.db.Prepare(db.buildSelect()); err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()

		// Pass query parameters and execute it
		if rows, err = stmt.Query(append(db.cteSelectValues, db.whereValues...)...); err != nil { //nolint:rowserrcheck // Scan reads the rows and checks
			return err
		}

	} else {
		// Raw has already executed the Query
		rows = db.rawRows
	}

	defer func() { _ = rows.Close() }()

	if ld == 1 {
		// if is a slice, find first element to decide how to use scan
		// otherwise use destIndirect
		var defaultElem reflect.Value
		var slicePtr reflect.Value
		switch destIndirect.Kind() {
		// slice
		case reflect.Slice:
			// create a new element, because slice usually is empty. Thus we have to dynamically create it
			defaultElem = reflect.Indirect(reflect.New(destIndirect.Type().Elem()))
			// Create a pointer to a slice value and set it to the slice
			realSlice := reflect.ValueOf(dest[0])
			slicePtr = reflect.New(realSlice.Type())
		default:
			defaultElem = destIndirect
		}

		// if defaultElem is a struct, extract its fields, pass it to scan (extracts the address)
		var interfaces []any
		if defaultElem.Kind() == reflect.Struct {
			fields := []reflect.StructField{}
			getFields(defaultElem.Interface(), &fields)
			// If there are no fields, and the destination of scan is just a variable
			// it means that it is a struct, but this struct doesn't contain igor decorations
			// The most common example is the .Scan(&time) (with time of type time.Time).
			// In this case, we have to pass the address of the variable to scan, like in the else of the parent if statement.
			if len(fields) == 0 {
				interfaces = append(interfaces, defaultElem.Addr().Interface())
			}
			for _, field := range fields {
				var fieldIndirect reflect.Value
				if destIndirect.Kind() == reflect.Slice {
					fieldIndirect = reflect.Indirect(reflect.Indirect(defaultElem.FieldByName(field.Name)))
				} else {
					fieldIndirect = reflect.Indirect(reflect.Indirect(destIndirect.Addr()).FieldByName(field.Name))
				}

				switch fieldIndirect.Kind() {
				// A field can be a slice of values (e.g. SQL `[]text`)
				case reflect.Slice:
					valueOfPtrType := fieldIndirect.Interface()
					typeOfPtr := reflect.TypeOf(valueOfPtrType)
					newPointerVariable := reflect.New(typeOfPtr)
					newPointedVariable := newPointerVariable.Elem()
					realSlice := reflect.New(newPointedVariable.Type()).Elem().Interface()
					slicePtr := &realSlice
					interfaces = append(interfaces, slicePtr)
				default:
					interfaces = append(interfaces, reflect.Indirect(defaultElem.FieldByName(field.Name)).Addr().Interface())
				}
			}
		} else {
			// else convert defaultElem into interfaces, use the address
			interfaces = append(interfaces, defaultElem.Addr().Interface())
		}

		fetchedRows := false
		for rows.Next() {
			fetchedRows = true
			// defaultElem fields are filled by Scan (scan result into fields as variadic arguments)
			if err = rows.Scan(interfaces...); err != nil {
				return err
			}
			// append result to dest (if the destination is a slice)
			if slicePtr.IsValid() {
				destIndirect.Set(reflect.Append(destIndirect, reflect.Indirect(defaultElem)))
			}
		}
		if err = rows.Err(); err != nil {
			return err
		}
		if !fetchedRows {
			return sql.ErrNoRows
		}
	} else {
		// Scan(field1, field2, ...)
		fetchedRows := false
		for rows.Next() {
			fetchedRows = true
			if err = rows.Scan(dest...); err != nil {
				return err
			}
		}
		if err = rows.Err(); err != nil {
			return err
		}
		if !fetchedRows {
			return sql.ErrNoRows
		}
	}
	return nil
}

// Exec prepares and execute a raw query and replace placeholders (?) with the one supported by PostgreSQL
// Exec panics if can't build the query
// Use Exec instead of Raw when you don't need the results (or there's no result)
func (db *Database) Exec(query string, args ...any) error {
	db = db.clone()
	if len(args) > 0 {
		stmt := db.commonRawQuery(query, args...)
		defer func() { _ = stmt.Close() }()
		_, e := stmt.Exec(db.whereValues...)
		return e
	}
	_, e := db.db.Exec(query)
	return e
}

// Raw prepares and executes a raw query and replace placeholders (?) with the one supported by PostgreSQL
// Raw panics if can't build the query
// To fetch results call Scan
func (db *Database) Raw(query string, args ...any) *Database {
	db = db.clone()
	var err error
	stmt := db.commonRawQuery(query, args...)
	defer func() { _ = stmt.Close() }()
	// Pass query parameters and executes the query
	if db.rawRows, err = stmt.Query(db.whereValues...); err != nil { //nolint:rowserrcheck // Scan reads the rows and checks
		db.panicLog(err.Error())
	}
	return db
}

// Where builds the WHERE clause. If a primary key is present in the struct
// only that field is used. Otherwise, every non empty field is ANDed.
// A struct whose fields are all empty, without other conditions, matches no row: it is a missing
// condition, not "every row"
// s can be a struct, in that case args are ignored
// or it can be a string, in that case args are the query parameters. Use ? placeholder
// If a where condition can't be generated it panics
func (db *Database) Where(s any, args ...any) *Database {
	db = db.clone()
	if reflect.TypeOf(s).Kind() == reflect.String {
		whereClause := reflect.ValueOf(s).String()
		// replace question marks with $n
		// handle cases like .Where("a = ? and b in (?)", 1, []int{1,2,4,6})
		// this must become: a = $1 and b in ($2, $3, $4, $5)
		var slicePos []int

		// since I'm looping through args, I'll build the whereFields with expanded slices if present
		var whereArgsExtended []any
		for i := range args {
			if reflect.TypeOf(args[i]).Kind() == reflect.Slice {
				slicePos = append(slicePos, i)
				slice := reflect.Indirect(reflect.ValueOf(args[i]))
				for k := 0; k < slice.Len(); k++ {
					whereArgsExtended = append(whereArgsExtended, reflect.Indirect(slice.Index(k)).Interface())
				}
			} else {
				whereArgsExtended = append(whereArgsExtended, args[i])
			}
		}

		if len(slicePos) > 0 {
			var buffer bytes.Buffer
			// build new where clause, using old where clause until we don't reach the ? associated with the
			// slice. Then replace that ? with len(slice) question marks.
			markCount := 0
			slicePosLen := len(slicePos)
			for _, c := range whereClause {
				if c == '?' {
					s := sort.SearchInts(slicePos, markCount)
					// if found a ? associated with a slice
					if s < slicePosLen && slicePos[s] == markCount {
						sliceLen := reflect.Indirect(reflect.ValueOf(args[markCount])).Len()
						for i := range sliceLen {
							buffer.WriteRune('?')
							if i != sliceLen-1 {
								buffer.WriteRune(',')
							}
						}
					} else {
						// if the ? is not associated with a ?, write it as is
						buffer.WriteRune(c)
					}
					markCount++
				} else {
					buffer.WriteRune(c)
				}
			}
			// build the new where clause and pass it to replaceMarks
			db.whereFields = append(db.whereFields, db.replaceMarks(buffer.String()))
			db.whereValues = append(db.whereValues, whereArgsExtended...)
		} else {
			db.whereFields = append(db.whereFields, db.replaceMarks(whereClause))
			db.whereValues = append(db.whereValues, args...)
		}
	} else {
		// must be a struct
		in := getStruct(s)
		key, value := primaryKey(s)

		// if a model has not been set, set the model as s.TableName()
		if len(db.tables) == 0 {
			db = db.Model(s.(DBModel))
		}

		escapedTableName := handleIdentifier(s.(DBModel).TableName())

		if key != "" && !isBlank(reflect.ValueOf(value)) {
			db.whereFields = append(db.whereFields, escapedTableName+"."+handleIdentifier(key))
			db.whereValues = append(db.whereValues, value)
		} else {
			// handle embedded anonymous struct
			fields := []reflect.StructField{}
			getFields(s, &fields)
			for _, fieldType := range fields {
				fieldValue := in.FieldByName(fieldType.Name)
				if !isBlank(fieldValue) {
					db.whereFields = append(db.whereFields, escapedTableName+"."+getColumnName(fieldType))
					db.whereValues = append(db.whereValues, fieldValue.Interface())
				}
			}
			if len(db.whereFields) == 0 {
				return db.Where("1 = ?", 0)
			}
		}
	}
	return db
}

// Limit sets the LIMIT value to the query
func (db *Database) Limit(limit int) *Database {
	db = db.clone()
	db.limit = limit
	return db
}

// Offset sets the OFFSET value to the query
func (db *Database) Offset(offset int) *Database {
	db = db.clone()
	db.offset = offset
	return db
}

// Order sets the ORDER BY value to the query
func (db *Database) Order(value string) *Database {
	db = db.clone()
	db.order = handleIdentifier(value)
	return db
}

// DB returns the current `*sql.DB`
// panics if called during a transaction
func (db *Database) DB() *sql.DB {
	return db.db.(*sql.DB)
}

// Transactions

// Begin initialize a transaction
// panics if begin has been already called
// Returns nil on error (if logger is enabled write error on log)
func (db *Database) Begin() *Database {
	db = db.clone()
	// Initialize transaction
	var tx *sql.Tx
	var err error
	if tx, err = db.db.(*sql.DB).Begin(); err != nil {
		db.printLog(err.Error())
		return nil
	}
	// backup db.db into db.connection
	db.connection = db.db.(*sql.DB)
	// replace db.db with the transaction
	db.db = tx
	return db
}

// Commit commits the transaction.
// Panics if the transaction is not started (you have to call Begin before)
func (db *Database) Commit() error {
	err := db.db.(*sql.Tx).Commit()
	// restore connection
	db.db = db.connection
	db.clear()
	return err
}

// Rollback rollbacks the transaction
// Panics if the transaction is not started (you have to call Begin before)
func (db *Database) Rollback() error {
	err := db.db.(*sql.Tx).Rollback()
	// restore connection
	db.db = db.connection
	db.clear()
	return err
}
