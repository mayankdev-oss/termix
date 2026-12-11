package migrations

import (
	"io/fs"
	"strings"
	"testing"
)

func TestEmbeddedMigrationsPresent(t *testing.T) {
	upBytes, err := fs.ReadFile(FS, "000001_init_schema.up.sql")
	if err != nil {
		t.Fatalf("read up migration: %v", err)
	}
	downBytes, err := fs.ReadFile(FS, "000001_init_schema.down.sql")
	if err != nil {
		t.Fatalf("read down migration: %v", err)
	}

	upSQL := string(upBytes)
	for _, want := range []string{
		"CREATE TABLE users",
		"CREATE TABLE sessions",
		"CREATE TABLE conversations",
		"CREATE TABLE messages",
		"BIGINT GENERATED ALWAYS AS IDENTITY",
		"uq_messages_idempotency",
		"idx_messages_conv_id_desc",
	} {
		if !strings.Contains(upSQL, want) {
			t.Errorf("up migration missing %q", want)
		}
	}

	downSQL := string(downBytes)
	for _, want := range []string{
		"DROP TABLE IF EXISTS messages",
		"DROP TABLE IF EXISTS conversations",
		"DROP TABLE IF EXISTS sessions",
		"DROP TABLE IF EXISTS users",
	} {
		if !strings.Contains(downSQL, want) {
			t.Errorf("down migration missing %q", want)
		}
	}

	dmUpBytes, err := fs.ReadFile(FS, "000002_add_dms.up.sql")
	if err != nil {
		t.Fatalf("read dm up migration: %v", err)
	}
	for _, want := range []string{"conversation_members", "dm_pairs", "'dm'"} {
		if !strings.Contains(string(dmUpBytes), want) {
			t.Errorf("dm up migration missing %q", want)
		}
	}
}
