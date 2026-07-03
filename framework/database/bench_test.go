package database

import (
	"testing"
)

func benchDB() *DB {
	return &DB{driver: DriverPostgres, grammar: postgresGrammar{}}
}

func BenchmarkBuildSelectSimple(b *testing.B) {
	db := benchDB()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		q := db.Table("users").Where("active = ?", true).Limit(10)
		sql, args := q.buildSelect()
		_ = sql
		_ = args
		q.release()
	}
}

func BenchmarkBuildSelectComplex(b *testing.B) {
	db := benchDB()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		q := db.Table("posts").
			Select("id", "user_id", "title", "created_at").
			Where("published = ?", true).
			Where("views > ?", 100).
			OrWhere("featured = ?", true).
			WhereIn("category_id", 1, 2, 3, 4).
			LeftJoin("users ON users.id = posts.user_id").
			GroupBy("id", "user_id").
			OrderBy("created_at DESC").
			Limit(25).
			Offset(50)
		sql, args := q.buildSelect()
		_ = sql
		_ = args
		q.release()
	}
}

func BenchmarkBuildDelete(b *testing.B) {
	db := benchDB()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		q := db.Table("sessions").Where("expires_at < ?", 0)
		sql, args := q.buildDeleteStmt()
		_ = sql
		_ = args
		q.release()
	}
}
