package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

type postgresTool struct {
	allowWrite bool
}

func (t *postgresTool) Name() string { return "postgres" }
func (t *postgresTool) ReadOnly() bool {
	return !t.allowWrite
}
func (t *postgresTool) Description() string {
	return "Inspect or query PostgreSQL. action=tables lists user tables. action=describe shows columns (table, optional schema). action=query runs one read-only statement. action=explain runs EXPLAIN on a read-only statement. INSERT/UPDATE/DELETE/DDL require allow_mutation=true and enabled writes. Connection: dsn, or host/port/user/password/database/sslmode, else MINIG_PG_DSN or PG* env vars."
}
func (t *postgresTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["action"],
		"properties": {
			"action": {"type": "string", "description": "tables, describe, query, or explain"},
			"sql": {"type": "string", "description": "SQL for query or explain"},
			"table": {"type": "string", "description": "Table name for describe"},
			"schema": {"type": "string", "description": "Schema name for describe (default public)"},
			"dsn": {"type": "string", "description": "postgres://user:pass@host:5432/db?sslmode=disable"},
			"host": {"type": "string"},
			"port": {"type": "integer"},
			"user": {"type": "string"},
			"password": {"type": "string"},
			"database": {"type": "string"},
			"sslmode": {"type": "string", "description": "disable, require, or verify-full"},
			"max_rows": {"type": "integer", "description": "Maximum data rows (default 40, max 200)"},
			"allow_mutation": {"type": "boolean", "description": "Permit one mutating statement when writes are enabled"}
		}
	}`)
}

func (t *postgresTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Action        string `json:"action"`
		SQL           string `json:"sql"`
		Table         string `json:"table"`
		Schema        string `json:"schema"`
		DSN           string `json:"dsn"`
		Host          string `json:"host"`
		Port          int    `json:"port"`
		User          string `json:"user"`
		Password      string `json:"password"`
		Database      string `json:"database"`
		SSLMode       string `json:"sslmode"`
		MaxRows       int    `json:"max_rows"`
		AllowMutation bool   `json:"allow_mutation"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse postgres arguments: %w", err)
	}
	cfg, err := resolvePGConfig(args.DSN, args.Host, args.Port, args.User, args.Password, args.Database, args.SSLMode)
	if err != nil {
		return "", err
	}
	if args.MaxRows <= 0 {
		args.MaxRows = 40
	}
	if args.MaxRows > 200 {
		args.MaxRows = 200
	}

	var statement string
	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "tables":
		statement = `SELECT table_schema, table_name, table_type FROM information_schema.tables WHERE table_schema NOT IN ('pg_catalog','information_schema') ORDER BY 1, 2`
	case "describe":
		if _, err := quoteIdent(args.Table); err != nil {
			return "", fmt.Errorf("table: %w", err)
		}
		schemaName := args.Schema
		if strings.TrimSpace(schemaName) == "" {
			schemaName = "public"
		}
		schemaLit, err := quoteLiteral(schemaName)
		if err != nil {
			return "", err
		}
		tableLit, err := quoteLiteral(strings.TrimSpace(args.Table))
		if err != nil {
			return "", err
		}
		statement = fmt.Sprintf(`SELECT column_name, data_type, is_nullable, column_default FROM information_schema.columns WHERE table_schema = %s AND table_name = %s ORDER BY ordinal_position`, schemaLit, tableLit)
	case "query":
		statement, err = prepareUserSQL(args.SQL, args.AllowMutation, t.allowWrite)
		if err != nil {
			return "", err
		}
	case "explain":
		statement, err = prepareUserSQL(args.SQL, false, false)
		if err != nil {
			return "", err
		}
		statement = "EXPLAIN " + statement
	default:
		return "", fmt.Errorf("unsupported postgres action %q", args.Action)
	}

	conn, err := dialPostgres(ctx, cfg)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	return conn.simpleQuery(statement, args.MaxRows)
}

func prepareUserSQL(sql string, allowMutation, writesEnabled bool) (string, error) {
	stmt, err := singleStatement(sql)
	if err != nil {
		return "", err
	}
	if sqlIsReadOnly(stmt) {
		return stmt, nil
	}
	if sqlIsBlockedDDL(stmt) {
		return "", errors.New("DROP, ALTER, CREATE, TRUNCATE, GRANT, REVOKE, COPY, CALL, and DO are not permitted")
	}
	if !allowMutation {
		return "", errors.New("statement is not read-only; set allow_mutation=true only for an intentional change")
	}
	if !writesEnabled {
		return "", errors.New("postgres mutations are disabled; enable workspace writes or MINIG_PG_ALLOW_WRITE")
	}
	return stmt, nil
}

func singleStatement(sql string) (string, error) {
	stmt := strings.TrimSpace(sql)
	stmt = strings.TrimSuffix(stmt, ";")
	stmt = strings.TrimSpace(stmt)
	if stmt == "" {
		return "", errors.New("sql is required")
	}
	stripped := stripSQLLiterals(stmt)
	if strings.Contains(stripped, ";") {
		return "", errors.New("only one SQL statement is allowed")
	}
	return stmt, nil
}

func sqlIsReadOnly(stmt string) bool {
	stripped := stripSQLLiterals(stmt)
	fields := strings.Fields(stripped)
	if len(fields) == 0 {
		return false
	}
	verb := strings.ToUpper(fields[0])
	switch verb {
	case "SELECT", "SHOW", "TABLE", "VALUES":
		return !hasMutationKeyword(stripped)
	case "WITH":
		return !hasMutationKeyword(stripped)
	case "EXPLAIN":
		return !hasMutationKeyword(stripped)
	default:
		return false
	}
}

func sqlIsBlockedDDL(stmt string) bool {
	upper := strings.ToUpper(stripSQLLiterals(stmt))
	for _, word := range []string{"DROP", "ALTER", "CREATE", "TRUNCATE", "GRANT", "REVOKE", "COPY", "CALL", "DO"} {
		if containsSQLWord(upper, word) {
			return true
		}
	}
	return false
}

func hasMutationKeyword(stripped string) bool {
	upper := strings.ToUpper(stripped)
	for _, word := range []string{"INSERT", "UPDATE", "DELETE", "DROP", "ALTER", "CREATE", "TRUNCATE", "GRANT", "REVOKE", "COPY", "CALL", "DO", "MERGE"} {
		if containsSQLWord(upper, word) {
			return true
		}
	}
	return false
}

func containsSQLWord(upper, word string) bool {
	for i := 0; i+len(word) <= len(upper); i++ {
		if upper[i:i+len(word)] != word {
			continue
		}
		beforeOK := i == 0 || !isSQLIdent(upper[i-1])
		afterOK := i+len(word) == len(upper) || !isSQLIdent(upper[i+len(word)])
		if beforeOK && afterOK {
			return true
		}
	}
	return false
}

func isSQLIdent(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func stripSQLLiterals(sql string) string {
	var b strings.Builder
	inSingle, inDouble, inLine, inBlock := false, false, false, false
	for i := 0; i < len(sql); i++ {
		ch := sql[i]
		switch {
		case inLine:
			if ch == '\n' {
				inLine = false
				b.WriteByte('\n')
			}
		case inBlock:
			if ch == '*' && i+1 < len(sql) && sql[i+1] == '/' {
				inBlock = false
				i++
				b.WriteByte(' ')
			}
		case inSingle:
			if ch == '\'' {
				if i+1 < len(sql) && sql[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
		case inDouble:
			if ch == '"' {
				inDouble = false
				b.WriteByte('x')
			}
		default:
			if ch == '-' && i+1 < len(sql) && sql[i+1] == '-' {
				inLine = true
				i++
				continue
			}
			if ch == '/' && i+1 < len(sql) && sql[i+1] == '*' {
				inBlock = true
				i++
				continue
			}
			if ch == '\'' {
				inSingle = true
				b.WriteByte(' ')
				continue
			}
			if ch == '"' {
				inDouble = true
				continue
			}
			b.WriteByte(ch)
		}
	}
	return b.String()
}

func quoteIdent(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsRune(name, 0) {
		return "", errors.New("identifier is empty")
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`, nil
}

func quoteLiteral(value string) (string, error) {
	if strings.ContainsRune(value, 0) {
		return "", errors.New("literal contains NUL")
	}
	return "'" + strings.ReplaceAll(value, "'", "''") + "'", nil
}

func resolvePGConfig(dsn, host string, port int, user, password, database, sslmode string) (pgConfig, error) {
	cfg := pgConfig{
		Host:     "127.0.0.1",
		Port:     5432,
		SSLMode:  "disable",
		User:     os.Getenv("PGUSER"),
		Password: os.Getenv("PGPASSWORD"),
		Database: os.Getenv("PGDATABASE"),
	}
	if v := strings.TrimSpace(os.Getenv("PGHOST")); v != "" {
		cfg.Host = v
	}
	if v := strings.TrimSpace(os.Getenv("PGPORT")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return pgConfig{}, fmt.Errorf("PGPORT: %w", err)
		}
		cfg.Port = n
	}
	if v := strings.TrimSpace(os.Getenv("PGSSLMODE")); v != "" {
		cfg.SSLMode = v
	}
	if v := strings.TrimSpace(os.Getenv("MINIG_PG_DSN")); v != "" && strings.TrimSpace(dsn) == "" {
		dsn = v
	}
	if strings.TrimSpace(dsn) != "" {
		parsed, err := parsePGDSN(dsn)
		if err != nil {
			return pgConfig{}, err
		}
		cfg = parsed
	}
	if strings.TrimSpace(host) != "" {
		cfg.Host = host
	}
	if port > 0 {
		cfg.Port = port
	}
	if strings.TrimSpace(user) != "" {
		cfg.User = user
	}
	if password != "" {
		cfg.Password = password
	}
	if strings.TrimSpace(database) != "" {
		cfg.Database = database
	}
	if strings.TrimSpace(sslmode) != "" {
		cfg.SSLMode = sslmode
	}
	if strings.TrimSpace(cfg.User) == "" {
		return pgConfig{}, errors.New("postgres user is required (pass user or set PGUSER)")
	}
	if strings.TrimSpace(cfg.Database) == "" {
		return pgConfig{}, errors.New("postgres database is required (pass database or set PGDATABASE)")
	}
	return cfg, nil
}

func parsePGDSN(dsn string) (pgConfig, error) {
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return pgConfig{}, fmt.Errorf("parse postgres dsn: %w", err)
		}
		cfg := pgConfig{Host: u.Hostname(), SSLMode: "disable"}
		if cfg.Host == "" {
			cfg.Host = "127.0.0.1"
		}
		cfg.Port = 5432
		if u.Port() != "" {
			n, err := strconv.Atoi(u.Port())
			if err != nil {
				return pgConfig{}, err
			}
			cfg.Port = n
		}
		if u.User != nil {
			cfg.User = u.User.Username()
			cfg.Password, _ = u.User.Password()
		}
		cfg.Database = strings.TrimPrefix(u.Path, "/")
		if mode := u.Query().Get("sslmode"); mode != "" {
			cfg.SSLMode = mode
		}
		return cfg, nil
	}
	cfg := pgConfig{Host: "127.0.0.1", Port: 5432, SSLMode: "disable"}
	for _, part := range strings.Fields(dsn) {
		key, val, ok := strings.Cut(part, "=")
		if !ok {
			return pgConfig{}, fmt.Errorf("invalid postgres dsn field %q", part)
		}
		switch strings.ToLower(key) {
		case "host":
			cfg.Host = val
		case "port":
			n, err := strconv.Atoi(val)
			if err != nil {
				return pgConfig{}, err
			}
			cfg.Port = n
		case "user":
			cfg.User = val
		case "password":
			cfg.Password = val
		case "dbname", "database":
			cfg.Database = val
		case "sslmode":
			cfg.SSLMode = val
		}
	}
	return cfg, nil
}

func pgWritesFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MINIG_PG_ALLOW_WRITE"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
