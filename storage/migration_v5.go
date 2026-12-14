package storage

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
)

// One ASCII token per lowercased code point makes even punctuation and single
// characters searchable as literal FTS phrases. Keep IP and name in separate columns.
func searchTokens(value string) string {
	var tokens strings.Builder
	for _, r := range strings.ToLower(value) {
		tokens.WriteByte('u')
		tokens.WriteString(strconv.FormatInt(int64(r), 16))
		tokens.WriteByte(' ')
	}

	return tokens.String()
}

func migrateV5(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, migrateSearchIndexes); err != nil {
		return fmt.Errorf("create SQLite search indexes: %w", err)
	}

	return nil
}

// The dictionaries and log references are immutable. Revision updates do not
// change tokens. Contentless deletes need the same tokens as the original insert.
const migrateSearchIndexes = `
CREATE INDEX idx_query_logs_domain ON query_logs(domain_id);
CREATE VIRTUAL TABLE entity_search USING fts5(value, content='', columnsize=0, tokenize='ascii');
CREATE VIRTUAL TABLE client_search USING fts5(ip, name, content='', columnsize=0, tokenize='ascii');
CREATE VIRTUAL TABLE log_clients USING fts5(ref, content='', columnsize=0, detail=none, tokenize='ascii');

INSERT INTO entity_search(rowid,value) SELECT id,search_tokens(value) FROM entities;
INSERT INTO client_search(rowid,ip,name) SELECT id,search_tokens(ip),search_tokens(name) FROM clients;
INSERT INTO log_clients(rowid,ref) SELECT id,'c'||client_id FROM query_logs;

CREATE TRIGGER entity_search_insert AFTER INSERT ON entities BEGIN
 INSERT INTO entity_search(rowid,value) VALUES(new.id,search_tokens(new.value));
END;
CREATE TRIGGER entity_search_delete AFTER DELETE ON entities BEGIN
 INSERT INTO entity_search(entity_search,rowid,value) VALUES('delete',old.id,search_tokens(old.value));
END;
CREATE TRIGGER client_search_insert AFTER INSERT ON clients BEGIN
 INSERT INTO client_search(rowid,ip,name) VALUES(new.id,search_tokens(new.ip),search_tokens(new.name));
END;
CREATE TRIGGER client_search_delete AFTER DELETE ON clients BEGIN
 INSERT INTO client_search(client_search,rowid,ip,name)
 VALUES('delete',old.id,search_tokens(old.ip),search_tokens(old.name));
END;
CREATE TRIGGER log_clients_insert AFTER INSERT ON query_logs BEGIN
 INSERT INTO log_clients(rowid,ref) VALUES(new.id,'c'||new.client_id);
END;
CREATE TRIGGER log_clients_delete AFTER DELETE ON query_logs BEGIN
 INSERT INTO log_clients(log_clients,rowid,ref) VALUES('delete',old.id,'c'||old.client_id);
END;`
