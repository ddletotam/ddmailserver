package db

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/ddletotam/ddmailserver/internal/crypto"
	_ "github.com/lib/pq"
)

// Queryable is an interface that both *sql.DB and *sql.Tx implement
type Queryable interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
	Query(query string, args ...interface{}) (*sql.Rows, error)
	QueryRow(query string, args ...interface{}) *sql.Row
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
}

type DB struct {
	*sql.DB
	// dirPassword checks the password of a member of staff against their
	// organization's directory (SetDirectoryPasswordCheck); nil — no
	// directory support, such users cannot sign in.
	dirPassword   DirectoryPasswordCheck
	encryptionKey string
	// keys remembers derived keys of stored secrets (see crypto.KeyCache);
	// nil — every decryption derives its key anew.
	keys *crypto.KeyCache
	// filesBytes: bytes a user's files take in lunlun.io (SetFilesBytes).
	filesBytes func(userID int64) int64
	// act throttles TouchActive (inactive.go).
	act activity
}

// Tx wraps a sql.Tx with encryption key for DB operations
type Tx struct {
	*sql.Tx
	encryptionKey string
}

// querier is what *DB and *Tx have in common. It lets one implementation of a
// write serve both the everyday path and a transactional caller, instead of the
// INSERT being copied into a second function that then drifts from the first.
//
// Both *sql.DB and *sql.Tx already satisfy this; DB and Tx inherit it by
// embedding.
type querier interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
	Query(query string, args ...interface{}) (*sql.Rows, error)
	QueryRow(query string, args ...interface{}) *sql.Row
}

// Connect establishes a connection to PostgreSQL
func Connect(dsn string) (*DB, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// Test the connection
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	// Set connection pool settings
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)

	return &DB{DB: db}, nil
}

// Close closes the database connection
func (db *DB) Close() error {
	return db.DB.Close()
}

// SetEncryptionKey sets the encryption key for encrypting/decrypting passwords
func (db *DB) SetEncryptionKey(key string) {
	db.encryptionKey = key
	db.keys = crypto.NewKeyCache()
}

// decryptSecret decrypts a stored password or token with the encryption key.
func (db *DB) decryptSecret(ciphertext string) (string, error) {
	if db.keys == nil {
		return crypto.DecryptPassword(ciphertext, db.encryptionKey)
	}
	return db.keys.Decrypt(ciphertext, db.encryptionKey)
}

// BeginTx starts a transaction with context
func (db *DB) BeginTx(ctx context.Context) (*Tx, error) {
	tx, err := db.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	return &Tx{Tx: tx, encryptionKey: db.encryptionKey}, nil
}

// EncryptionKey returns the encryption key for the transaction
func (tx *Tx) EncryptionKey() string {
	return tx.encryptionKey
}
