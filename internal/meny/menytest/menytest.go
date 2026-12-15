// Package menytest gives tests a meny-scrape database with the real
// schema (schema.sql, dumped from production without data).
//
// Set MENY_TEST_DSN to a MySQL 8 server where the user may create and drop
// databases; every test gets its own, dropped afterwards. E.g.
//
//	docker run -d --name meny-test -e MYSQL_ROOT_PASSWORD=test -e MYSQL_DATABASE=meny -p 127.0.0.1:33099:3306 mysql:8
//	MENY_TEST_DSN='root:test@tcp(127.0.0.1:33099)/meny' go test ./...
//
// Without it the tests that need the database are skipped.
package menytest

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-sql-driver/mysql"
)

//go:embed schema.sql
var schema string

// UserID is the user the fixtures belong to; OtherUserID is someone else.
const (
	UserID      = 1
	OtherUserID = 2
)

var seq atomic.Int64

// DSN returns a new database with the schema and a few foods, or skips
// the test.
func DSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("MENY_TEST_DSN")
	if dsn == "" {
		t.Skip("MENY_TEST_DSN not set")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ""
	cfg.MultiStatements = true
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	name := fmt.Sprintf("menytest_%d_%d", os.Getpid(), seq.Add(1))
	if _, err := db.ExecContext(ctx, "CREATE DATABASE "+name+" CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db, err := sql.Open("mysql", cfg.FormatDSN()); err == nil {
			db.Exec("DROP DATABASE IF EXISTS " + name)
			db.Close()
		}
	})
	if _, err := db.ExecContext(ctx, "USE "+name+";"+schema+fixtures); err != nil {
		t.Fatal(err)
	}
	cfg.DBName, cfg.MultiStatements = name, false
	return cfg.FormatDSN()
}

// Products: id, title, subtitle, kg, kcal, protein, fat, carbs, fiber.
var products = [][]string{
	{"lok1", "Gul løk", "Pr stk, First price", "0.16", "32", "1.1", "0.1", "6", "1.6"},
	{"lok2", "Løk", "Gul 4stk 700g Strømpe", "0.7", "32", "1.1", "0.1", "6", "1.6"},
	{"lokringer", "Løkringer", "300g Hoff", "0.3", "200", "3", "10", "25", "1"},
	{"gulrot", "Gulrot", "1kg pose First Price", "1", "36", "0.7", "0.1", "6.7", "3"},
	{"flote", "Kremfløte 37%", "3dl Tine", "0.3", "353", "2.1", "37", "3", "0"},
	{"olje", "Olivenolje", "500ml Eldorado", "0.5", "900", "0", "100", "0", "0"},
	{"sotpotet", "Søtpotet", "Pr stk", "0.35", "80", "1.4", "0.2", "17", "3"},
	{"kylling", "Kyllingfilet", "700g Prior", "0.7", "111", "23", "1.8", "0", "0"},
	{"lettmelk", "Lettmelk", "1l Tine", "1", "38", "3.5", "0.5", "4.6", "0"},
	{"melkesjokolade", "Melkesjokolade", "200g Freia", "0.2", "540", "8", "31", "56", "2"},
	{"grillpolse", "Grillpølse", "600g Gilde", "0.6", "250", "12", "21", "3", "0"},
	{"rodlok", "Rødløk", "Pr stk", "0.1", "40", "1.2", "0.1", "8", "NULL"}, // the shop lists no fiber
}

var fixtures = func() string {
	var b strings.Builder
	b.WriteString("INSERT INTO users (id, email, password_hash, calorie_goal) VALUES (1, 'me@example.com', 'x', 2000), (2, 'other@example.com', 'x', 1800);")
	for _, p := range products {
		b.WriteString("INSERT INTO products (doc_id, chain_id, store_id, title, subtitle, weight_kg, calories_kcal, protein_g, fat_g, carbs_g, fiber_g, raw_json, scraped_at, first_seen) VALUES ('" +
			p[0] + "', '1300', '7080001271923', '" + p[1] + "', '" + p[2] + "', " + strings.Join(p[3:], ", ") + ", '{}', 'x', 'x');")
	}
	// A hidden product and one without nutrition are never offered.
	b.WriteString("INSERT INTO products (doc_id, chain_id, store_id, title, calories_kcal, is_hidden, raw_json, scraped_at, first_seen) VALUES ('hidden', '1', '1', 'Gul løk gammel', 30, 1, '{}', 'x', 'x');")
	b.WriteString("INSERT INTO products (doc_id, chain_id, store_id, title, raw_json, scraped_at, first_seen) VALUES ('nokcal', '1', '1', 'Gul løk ukjent', '{}', 'x', 'x');")
	// The user's correction of the cream.
	b.WriteString("INSERT INTO user_product_overrides (user_id, doc_id, calories_kcal) VALUES (1, 'flote', 340);")
	return b.String()
}()
