// Package testpg starts a disposable, real PostgreSQL instance for Go tests
// using fergusstrange/embedded-postgres. No external PostgreSQL server or
// container runtime is required.
package testpg

import (
	"database/sql"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	_ "github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Server wraps a running embedded PostgreSQL instance started for one test
// binary (TestMain). Call Stop() before exiting TestMain.
type Server struct {
	pg      *embeddedpostgres.EmbeddedPostgres
	port    uint32
	tmpDir  string
	adminDB *sql.DB
	dbSeq   atomic.Uint64
}

// Start launches a fresh embedded PostgreSQL server on an ephemeral localhost
// port with isolated runtime/data directories.
func Start() (*Server, error) {
	tmpDir, err := os.MkdirTemp("", "cpidelivery-testpg-*")
	if err != nil {
		return nil, fmt.Errorf("testpg: mkdir temp: %w", err)
	}

	// Share the binary download cache across runs while isolating runtime/data
	// per test binary so parallel `go test ./...` packages never collide.
	cacheDir, err := os.UserCacheDir()
	if err != nil || cacheDir == "" {
		cacheDir = os.TempDir()
	}
	cacheDir = filepath.Join(cacheDir, "cpidelivery-embedded-postgres")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("testpg: mkdir cache: %w", err)
	}

	// Serialize binary cache download/extraction AND ephemeral port binding across
	// parallel `go test ./...` package binaries so a cold cache never corrupts and
	// two concurrent packages never grab the same port before postgres binds it.
	lockFile, err := os.OpenFile(cacheDir+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("testpg: open cache lock: %w", err)
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		_ = lockFile.Close()
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("testpg: flock cache: %w", err)
	}
	defer func() {
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
		_ = lockFile.Close()
	}()

	port, err := freePort()
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("testpg: allocate port: %w", err)
	}

	cfg := embeddedpostgres.DefaultConfig().
		Version(embeddedpostgres.V15).
		Username("postgres").
		Password("postgres").
		Database("postgres").
		Port(port).
		CachePath(cacheDir).
		RuntimePath(filepath.Join(tmpDir, "runtime")).
		DataPath(filepath.Join(tmpDir, "data")).
		BinariesPath(filepath.Join(tmpDir, "bin")).
		StartParameters(map[string]string{
			"max_connections":    "300",
			"fsync":              "off",
			"synchronous_commit": "off",
			"full_page_writes":   "off",
		}).
		Logger(io.Discard)

	pg := embeddedpostgres.NewDatabase(cfg)
	if err := pg.Start(); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("testpg: start embedded postgres on port %d: %w", port, err)
	}

	adminDSN := fmt.Sprintf("postgres://postgres:postgres@127.0.0.1:%d/postgres?sslmode=disable", port)
	adminDB, err := sql.Open("pgx", adminDSN)
	if err != nil {
		_ = pg.Stop()
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("testpg: open admin conn: %w", err)
	}

	return &Server{
		pg:      pg,
		port:    port,
		tmpDir:  tmpDir,
		adminDB: adminDB,
	}, nil
}

// DSN returns a pgx-compatible connection string for the named database.
func (s *Server) DSN(dbName string) string {
	return fmt.Sprintf("postgres://postgres:postgres@127.0.0.1:%d/%s?sslmode=disable", s.port, dbName)
}

// OpenDefault opens a GORM handle on the default "postgres" database.
func (s *Server) OpenDefault() (*gorm.DB, error) {
	return openGorm(s.DSN("postgres"))
}

// NewDatabase creates a brand-new, isolated PostgreSQL database on this server,
// opens a GORM handle to it, and drops it automatically on t.Cleanup.
func (s *Server) NewDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	name := fmt.Sprintf("testdb_%d", s.dbSeq.Add(1))
	if _, err := s.adminDB.Exec(fmt.Sprintf(`CREATE DATABASE %q`, name)); err != nil {
		t.Fatalf("testpg: create database %s: %v", name, err)
	}
	gdb, err := openGorm(s.DSN(name))
	if err != nil {
		t.Fatalf("testpg: open database %s: %v", name, err)
	}
	t.Cleanup(func() {
		if sqlDB, err := gdb.DB(); err == nil {
			_ = sqlDB.Close()
		}
		_, _ = s.adminDB.Exec(fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, name))
	})
	return gdb
}

// Stop shuts down PostgreSQL and removes its temporary data directory.
func (s *Server) Stop() {
	if s == nil {
		return
	}
	if s.adminDB != nil {
		_ = s.adminDB.Close()
	}
	if s.pg != nil {
		_ = s.pg.Stop()
	}
	if s.tmpDir != "" {
		_ = os.RemoveAll(s.tmpDir)
	}
}

func openGorm(dsn string) (*gorm.DB, error) {
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	return gorm.Open(postgres.New(postgres.Config{Conn: conn}), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
}

func freePort() (uint32, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return uint32(l.Addr().(*net.TCPAddr).Port), nil
}
