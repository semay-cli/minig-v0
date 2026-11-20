package builtin

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const pgProtocolVersion = 196608

type pgConfig struct {
	Host     string
	Port     int
	User     string
	Password string
	Database string
	SSLMode  string
}

type pgConn struct {
	conn net.Conn
	r    *bufio.Reader
}

func dialPostgres(ctx context.Context, cfg pgConfig) (*pgConn, error) {
	if cfg.Port <= 0 {
		cfg.Port = 5432
	}
	if cfg.Host == "" {
		cfg.Host = "127.0.0.1"
	}
	if cfg.User == "" {
		return nil, errors.New("postgres user is required")
	}
	if cfg.Database == "" {
		return nil, errors.New("postgres database is required")
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.SSLMode))
	if mode == "" {
		mode = "disable"
	}
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	dialer := net.Dialer{Timeout: 4 * time.Second}
	raw, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("connect postgres %s: %w", addr, err)
	}
	conn := raw
	switch mode {
	case "disable":
	case "require", "verify-full":
		if err := writeStartup(conn, sslRequest()); err != nil {
			conn.Close()
			return nil, err
		}
		buf := make([]byte, 1)
		if _, err := io.ReadFull(conn, buf); err != nil {
			conn.Close()
			return nil, fmt.Errorf("read ssl response: %w", err)
		}
		if buf[0] != 'S' {
			conn.Close()
			return nil, errors.New("postgres server refused SSL")
		}
		tlsCfg := &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}
		if mode == "require" {
			tlsCfg.InsecureSkipVerify = true
		}
		tlsConn := tls.Client(conn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, fmt.Errorf("postgres tls handshake: %w", err)
		}
		conn = tlsConn
	default:
		conn.Close()
		return nil, fmt.Errorf("unsupported sslmode %q", cfg.SSLMode)
	}

	pc := &pgConn{conn: conn, r: bufio.NewReader(conn)}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if err := writeStartup(conn, startupMessage(cfg.User, cfg.Database)); err != nil {
		pc.Close()
		return nil, err
	}
	if err := pc.authenticate(cfg.User, cfg.Password); err != nil {
		pc.Close()
		return nil, err
	}
	return pc, nil
}

func (p *pgConn) Close() {
	if p != nil && p.conn != nil {
		_ = p.conn.Close()
	}
}

func (p *pgConn) simpleQuery(sql string, maxRows int) (string, error) {
	if maxRows <= 0 {
		maxRows = 40
	}
	if err := p.writeMsg('Q', append([]byte(sql), 0)); err != nil {
		return "", err
	}
	var cols []string
	var rows [][]string
	truncated := false
	complete := ""
	for {
		typ, body, err := p.readMsg()
		if err != nil {
			return "", err
		}
		switch typ {
		case 'T':
			cols, err = parseRowDescription(body)
			if err != nil {
				return "", err
			}
		case 'D':
			row, err := parseDataRow(body)
			if err != nil {
				return "", err
			}
			if len(rows) < maxRows {
				rows = append(rows, row)
			} else {
				truncated = true
			}
		case 'C':
			complete = cstring(body)
		case 'E':
			return "", pgError(body)
		case 'N':
			continue
		case 'Z':
			return formatPGTable(cols, rows, complete, truncated), nil
		default:
			continue
		}
	}
}

func (p *pgConn) authenticate(user, password string) error {
	var clientFirstBare, serverFirst, expectServer string
	for {
		typ, body, err := p.readMsg()
		if err != nil {
			return err
		}
		switch typ {
		case 'E':
			return pgError(body)
		case 'Z':
			return nil
		case 'S', 'K', 'N':
			continue
		case 'R':
			if len(body) < 4 {
				return errors.New("short postgres auth message")
			}
			code := binary.BigEndian.Uint32(body[:4])
			switch code {
			case 0:
				continue
			case 3:
				if err := p.writeMsg('p', append([]byte(password), 0)); err != nil {
					return err
				}
			case 5:
				if len(body) < 8 {
					return errors.New("postgres md5 auth is missing a salt")
				}
				pw := md5Password(user, password, body[4:8])
				if err := p.writeMsg('p', append([]byte(pw), 0)); err != nil {
					return err
				}
			case 10:
				nonce, err := randomNonce()
				if err != nil {
					return err
				}
				clientFirstBare = "n=" + saslEscape(user) + ",r=" + nonce
				if err := p.writeSASLInitial("n,," + clientFirstBare); err != nil {
					return err
				}
			case 11:
				serverFirst = string(body[4:])
				final, sig, err := scramClientFinal(password, clientFirstBare, serverFirst)
				if err != nil {
					return err
				}
				expectServer = sig
				if err := p.writeMsg('p', []byte(final)); err != nil {
					return err
				}
			case 12:
				got := strings.TrimSpace(string(body[4:]))
				if expectServer != "" && got != "v="+expectServer {
					return errors.New("postgres SCRAM server signature mismatch")
				}
			default:
				return fmt.Errorf("unsupported postgres auth method %d", code)
			}
		default:
			continue
		}
	}
}

func (p *pgConn) readMsg() (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(p.r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := int(binary.BigEndian.Uint32(hdr[1:]))
	if n < 4 || n > 8<<20 {
		return 0, nil, fmt.Errorf("invalid postgres message length %d", n)
	}
	body := make([]byte, n-4)
	if _, err := io.ReadFull(p.r, body); err != nil {
		return 0, nil, err
	}
	return hdr[0], body, nil
}

func (p *pgConn) writeMsg(typ byte, payload []byte) error {
	hdr := make([]byte, 5)
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:], uint32(4+len(payload)))
	_, err := p.conn.Write(append(hdr, payload...))
	return err
}

func (p *pgConn) writeSASLInitial(clientFirst string) error {
	var payload []byte
	payload = append(payload, []byte("SCRAM-SHA-256")...)
	payload = append(payload, 0)
	lenBuf := make([]byte, 4)
	binary.BigEndian.PutUint32(lenBuf, uint32(len(clientFirst)))
	payload = append(payload, lenBuf...)
	payload = append(payload, []byte(clientFirst)...)
	return p.writeMsg('p', payload)
}

func startupMessage(user, database string) []byte {
	var b []byte
	b = append(b, 0, 0, 0, 0)
	ver := make([]byte, 4)
	binary.BigEndian.PutUint32(ver, pgProtocolVersion)
	b = append(b, ver...)
	b = appendCString(b, "user", user)
	b = appendCString(b, "database", database)
	b = appendCString(b, "client_encoding", "UTF8")
	b = append(b, 0)
	binary.BigEndian.PutUint32(b[:4], uint32(len(b)))
	return b
}

func sslRequest() []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint32(b[:4], 8)
	binary.BigEndian.PutUint32(b[4:], 80877103)
	return b
}

func writeStartup(w io.Writer, msg []byte) error {
	_, err := w.Write(msg)
	return err
}

func appendCString(dst []byte, key, value string) []byte {
	dst = append(dst, key...)
	dst = append(dst, 0)
	dst = append(dst, value...)
	dst = append(dst, 0)
	return dst
}

func cstring(b []byte) string {
	if i := indexByte(b, 0); i >= 0 {
		return string(b[:i])
	}
	return string(b)
}

func indexByte(b []byte, c byte) int {
	for i, v := range b {
		if v == c {
			return i
		}
	}
	return -1
}

func parseRowDescription(body []byte) ([]string, error) {
	if len(body) < 2 {
		return nil, errors.New("short row description")
	}
	n := int(binary.BigEndian.Uint16(body[:2]))
	rest := body[2:]
	cols := make([]string, 0, n)
	for i := 0; i < n; i++ {
		end := indexByte(rest, 0)
		if end < 0 {
			return nil, errors.New("truncated column name")
		}
		cols = append(cols, string(rest[:end]))
		rest = rest[end+1:]
		if len(rest) < 18 {
			return nil, errors.New("truncated column metadata")
		}
		rest = rest[18:]
	}
	return cols, nil
}

func parseDataRow(body []byte) ([]string, error) {
	if len(body) < 2 {
		return nil, errors.New("short data row")
	}
	n := int(binary.BigEndian.Uint16(body[:2]))
	rest := body[2:]
	row := make([]string, 0, n)
	for i := 0; i < n; i++ {
		if len(rest) < 4 {
			return nil, errors.New("truncated data row")
		}
		ln := int32(binary.BigEndian.Uint32(rest[:4]))
		rest = rest[4:]
		if ln < 0 {
			row = append(row, "NULL")
			continue
		}
		if len(rest) < int(ln) {
			return nil, errors.New("truncated data field")
		}
		cell := string(rest[:ln])
		if len(cell) > 80 {
			cell = cell[:80] + "..."
		}
		row = append(row, strings.ReplaceAll(cell, "\n", " "))
		rest = rest[int(ln):]
	}
	return row, nil
}

func pgError(body []byte) error {
	var severity, message, code string
	for len(body) > 0 {
		field := body[0]
		body = body[1:]
		if field == 0 {
			break
		}
		end := indexByte(body, 0)
		if end < 0 {
			break
		}
		val := string(body[:end])
		body = body[end+1:]
		switch field {
		case 'S':
			severity = val
		case 'M':
			message = val
		case 'C':
			code = val
		}
	}
	if message == "" {
		message = "postgres error"
	}
	if code != "" {
		return fmt.Errorf("%s %s: %s", severity, code, message)
	}
	return errors.New(message)
}

func formatPGTable(cols []string, rows [][]string, complete string, truncated bool) string {
	var buf strings.Builder
	if len(cols) > 0 {
		buf.WriteString(strings.Join(cols, " | "))
		buf.WriteByte('\n')
		for i, row := range rows {
			if i > 0 {
				buf.WriteByte('\n')
			}
			buf.WriteString(strings.Join(row, " | "))
		}
		if len(rows) > 0 {
			buf.WriteByte('\n')
		}
	}
	if complete != "" {
		buf.WriteString(complete)
		buf.WriteByte('\n')
	}
	if truncated {
		buf.WriteString("(more rows omitted)\n")
	}
	if buf.Len() == 0 {
		return "(no rows)"
	}
	return strings.TrimRight(buf.String(), "\n")
}

func md5Password(user, password string, salt []byte) string {
	inner := md5.Sum([]byte(password + user))
	innerHex := hex.EncodeToString(inner[:])
	outer := md5.Sum(append([]byte(innerHex), salt...))
	return "md5" + hex.EncodeToString(outer[:])
}

func randomNonce() (string, error) {
	raw := make([]byte, 18)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(raw), nil
}

func saslEscape(user string) string {
	user = strings.ReplaceAll(user, "=", "=3D")
	user = strings.ReplaceAll(user, ",", "=2C")
	return user
}

func scramClientFinal(password, clientFirstBare, serverFirst string) (string, string, error) {
	nonce, salt, iter, err := parseServerFirst(serverFirst)
	if err != nil {
		return "", "", err
	}
	if !strings.Contains(clientFirstBare, ",r=") || !strings.HasPrefix(nonce, clientNonce(clientFirstBare)) {
		return "", "", errors.New("postgres SCRAM nonce mismatch")
	}
	clientFinalNoProof := "c=biws,r=" + nonce
	authMsg := clientFirstBare + "," + serverFirst + "," + clientFinalNoProof
	salted := pbkdf2HMACSHA256([]byte(password), salt, iter, 32)
	clientKey := hmacSHA256(salted, []byte("Client Key"))
	storedKey := sha256Sum(clientKey)
	clientSig := hmacSHA256(storedKey, []byte(authMsg))
	proof := xorBytes(clientKey, clientSig)
	serverKey := hmacSHA256(salted, []byte("Server Key"))
	serverSig := base64.StdEncoding.EncodeToString(hmacSHA256(serverKey, []byte(authMsg)))
	final := clientFinalNoProof + ",p=" + base64.StdEncoding.EncodeToString(proof)
	return final, serverSig, nil
}

func clientNonce(clientFirstBare string) string {
	_, rest, ok := strings.Cut(clientFirstBare, ",r=")
	if !ok {
		return ""
	}
	return rest
}

func parseServerFirst(msg string) (nonce string, salt []byte, iter int, err error) {
	parts := strings.Split(msg, ",")
	for _, part := range parts {
		switch {
		case strings.HasPrefix(part, "r="):
			nonce = strings.TrimPrefix(part, "r=")
		case strings.HasPrefix(part, "s="):
			salt, err = base64.StdEncoding.DecodeString(strings.TrimPrefix(part, "s="))
			if err != nil {
				return "", nil, 0, fmt.Errorf("decode SCRAM salt: %w", err)
			}
		case strings.HasPrefix(part, "i="):
			iter, err = strconv.Atoi(strings.TrimPrefix(part, "i="))
			if err != nil {
				return "", nil, 0, fmt.Errorf("decode SCRAM iterations: %w", err)
			}
		}
	}
	if nonce == "" || len(salt) == 0 || iter <= 0 {
		return "", nil, 0, errors.New("incomplete SCRAM server-first message")
	}
	if iter > 100000 {
		return "", nil, 0, errors.New("SCRAM iteration count is too high")
	}
	return nonce, salt, iter, nil
}

func pbkdf2HMACSHA256(password, salt []byte, iter, keyLen int) []byte {
	return pbkdf2(sha256.New, password, salt, iter, keyLen)
}

func pbkdf2(h func() hash.Hash, password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(h, password)
	hashLen := prf.Size()
	numBlocks := (keyLen + hashLen - 1) / hashLen
	var buf []byte
	for block := 1; block <= numBlocks; block++ {
		prf.Reset()
		_, _ = prf.Write(salt)
		var counter [4]byte
		binary.BigEndian.PutUint32(counter[:], uint32(block))
		_, _ = prf.Write(counter[:])
		u := prf.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 2; i <= iter; i++ {
			prf.Reset()
			_, _ = prf.Write(u)
			u = prf.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		buf = append(buf, t...)
	}
	return buf[:keyLen]
}

func hmacSHA256(key, msg []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(msg)
	return mac.Sum(nil)
}

func sha256Sum(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

func xorBytes(a, b []byte) []byte {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	out := make([]byte, n)
	for i := 0; i < n; i++ {
		out[i] = a[i] ^ b[i]
	}
	return out
}
