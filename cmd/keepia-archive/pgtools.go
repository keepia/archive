package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/keepia/archive/internal/config"
)

// The connection of pg_dump and pg_restore without Docker Compose (#540).
//
// The tools get their whole environment from this process (config.ChildEnv),
// so no PG* variable of the process reaches them. Host, port, user, database
// and password come from the app's own parse of KEEPIA_ARCHIVE_DATABASE_URL
// (pgconn.ParseConfig, which reads PGHOST, PGPORT, PGUSER, PGDATABASE,
// PGPASSWORD and the passfile as the app's connection does). The TLS and
// authentication settings come from the connection string only. Where the
// process environment would give the app a setting the tools cannot get,
// the commands refuse, and a cross-check proves that what the tools get
// yields the same connection attempts as the app's connection.

// pgToolTLSKeys are the TLS and authentication keys of the connection
// string that the tools get, as libpq variables. Their order is the order
// of the variables in the tools' environment.
var pgToolTLSKeys = []struct{ key, env string }{
	{"sslmode", "PGSSLMODE"},
	{"sslrootcert", "PGSSLROOTCERT"},
	{"sslcert", "PGSSLCERT"},
	{"sslkey", "PGSSLKEY"},
	{"sslsni", "PGSSLSNI"},
	{"sslnegotiation", "PGSSLNEGOTIATION"},
	{"sslcertmode", "PGSSLCERTMODE"},
	{"target_session_attrs", "PGTARGETSESSIONATTRS"},
	{"channel_binding", "PGCHANNELBINDING"},
	{"require_auth", "PGREQUIREAUTH"},
}

// pgToolConnKeys are the other keys the tools get, as libpq variables.
var pgToolConnKeys = []struct{ key, env string }{
	{"host", "PGHOST"},
	{"port", "PGPORT"},
	{"user", "PGUSER"},
	{"dbname", "PGDATABASE"},
	{"password", "PGPASSWORD"},
}

// pgToolFixedKeys are settings the tools always get, whatever the
// process or the connection string says. gssencmode=disable: libpq built
// with GSSAPI prefers GSSAPI encryption to TLS, whatever sslmode says,
// where Kerberos credentials and the server allow it; pgx, the app's
// driver, never uses it. It is not in the cross-check string, which pgx
// would send as a runtime parameter.
var pgToolFixedKeys = []struct{ key, env, value string }{
	{"gssencmode", "PGGSSENCMODE", "disable"},
}

// pgToolRefusedEnv are variables pgx reads that cannot reach the tools at
// all: a service and its file (the tools would read other settings than the
// app), and the client key's password (libpq has no variable for it, and
// the command line is ruled out).
var pgToolRefusedEnv = []string{"PGSERVICE", "PGSERVICEFILE", "PGSSLPASSWORD"}

// pgToolRefusedKeys are the connection-string keys refused for the same
// reasons.
var pgToolRefusedKeys = []string{"service", "servicefile", "sslpassword"}

// pgToolDocs points the operator at the section that explains the inputs.
const pgToolDocs = `see "Backups without Docker" in the operations guide`

// pgToolConn is the connection of pg_dump or pg_restore: one map of libpq
// keywords, from which both the tools' environment (env) and the string
// of the cross-check (checkString) are built: the tools get exactly the
// settings the cross-check compares. It holds host, port, user, dbname,
// the password when there is one, every TLS key with its value (the
// connection string's, else the default pgx takes, the certificate files
// under HOME/.postgresql named as paths), and gssencmode.
type pgToolConn struct {
	settings map[string]string
}

// resolvePgToolConn resolves the connection of tool (pg_dump or
// pg_restore) for databaseURL in the process environment environ
// (os.Environ). It refuses where the tool would connect differently from
// the app's own connection. Its errors name variables and keys, never a
// value.
func resolvePgToolConn(tool, databaseURL string, environ []string) (*pgToolConn, error) {
	given, err := connStringSettings(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", config.EnvDatabaseURL, err)
	}
	// Before the app's parse, which reads a service file.
	if err := refusePgToolInputs(tool, given, environ); err != nil {
		return nil, err
	}
	app, err := pgconn.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", config.EnvDatabaseURL, err)
	}
	conn := &pgToolConn{settings: map[string]string{}}
	hosts, ports := pgAttemptHosts(app)
	conn.settings["host"] = strings.Join(hosts, ",")
	conn.settings["port"] = strings.Join(ports, ",")
	conn.settings["user"] = app.User
	conn.settings["dbname"] = app.Database
	if app.Password != "" {
		conn.settings["password"] = app.Password
	}
	defaults, homeOK := libpqTLSDefaults()
	for _, k := range pgToolTLSKeys {
		// An empty value is the default. Where pgx reads an empty value
		// differently from the default (an empty sslrootcert is no root
		// certificate for pgx), the cross-check refuses.
		v := given[k.key]
		if v == "" {
			v = defaults[k.key]
		}
		conn.settings[k.key] = v
	}
	// Whatever the mode: a lone default key is dropped on every
	// connection, not only where the cross-check's parse would refuse it.
	conn.dropLoneDefaultKey(given, defaults)
	if usesTLS(app) {
		if err := refuseHomeDefaults(tool, given, homeOK); err != nil {
			return nil, err
		}
	}
	if err := conn.derivePgxMode(tool); err != nil {
		return nil, err
	}
	if usesTLS(app) {
		if err := conn.refuseVerifyWithoutRoot(tool); err != nil {
			return nil, err
		}
	}
	for _, k := range pgToolFixedKeys {
		conn.settings[k.key] = k.value
	}
	tools, err := pgconn.ParseConfig(conn.checkString())
	if err != nil {
		return nil, fmt.Errorf("the connection settings of %s do not parse (%w); %s", tool, err, pgToolDocs)
	}
	if err := comparePgConfigs(app, tools); err != nil {
		return nil, fmt.Errorf("%s would connect differently from the app: %w; put the TLS settings into %s (%s)", tool, err, config.EnvDatabaseURL, pgToolDocs)
	}
	return conn, nil
}

// usesTLS reports whether any connection attempt of cfg uses TLS.
func usesTLS(cfg *pgconn.Config) bool {
	for _, a := range pgAttempts(cfg) {
		if a.TLSConfig != nil {
			return true
		}
	}
	return false
}

// refuseHomeDefaults refuses default certificate files that the tools
// cannot be given exactly: without HOME pgx looks for none while libpq
// looks in the account's home directory; and a client certificate under
// HOME/.postgresql without its key, which pgx ignores and libpq refuses
// at connect time, after the audit entry. A key without the certificate
// is dropped instead (dropLoneDefaultKey): both ignore it.
func refuseHomeDefaults(tool string, given map[string]string, homeOK bool) error {
	unset := func(key string) bool { return given[key] == "" }
	if !homeOK && (unset("sslrootcert") || unset("sslcert") || unset("sslkey")) {
		return fmt.Errorf("HOME is not set, so %s would look for its certificate files elsewhere than the app; set HOME or put sslrootcert, sslcert and sslkey into %s (%s)",
			tool, config.EnvDatabaseURL, pgToolDocs)
	}
	if homeOK && unset("sslcert") && unset("sslkey") {
		d, _ := libpqTLSDefaults()
		if fileExists(d["sslcert"]) && !fileExists(d["sslkey"]) {
			return fmt.Errorf("HOME/.postgresql holds postgresql.crt without postgresql.key, which %s refuses; add the key or remove the certificate (%s)",
				tool, pgToolDocs)
		}
	}
	return nil
}

// dropLoneDefaultKey leaves the default client key out of c's settings
// where the URL sets neither sslcert nor sslkey and the default
// certificate is missing while the key exists: pgx ignores a lone key
// (its defaults need both files) and libpq reads a key only once a
// certificate is loaded, with TLS or without. On a connection with TLS
// the cross-check's parse would refuse a lone sslkey in its string;
// without it the key would merely be passed, unused. Whatever the mode,
// the key reaches neither the tools' environment nor the cross-check
// string.
func (c *pgToolConn) dropLoneDefaultKey(given, defaults map[string]string) {
	if given["sslcert"] == "" && given["sslkey"] == "" &&
		!fileExists(defaults["sslcert"]) && fileExists(defaults["sslkey"]) {
		delete(c.settings, "sslkey")
	}
}

// derivePgxMode gives the tools the sslmode pgx derives from other keys,
// which libpq would refuse at connect time, after the audit entry:
// sslnegotiation=direct raises prefer (the default) to require, and
// sslrootcert=system makes every mode verify-full. A direct negotiation
// with allow or disable, which pgx accepts and libpq refuses, is refused
// here.
func (c *pgToolConn) derivePgxMode(tool string) error {
	mode := c.settings["sslmode"]
	if c.settings["sslnegotiation"] == "direct" {
		switch mode {
		case "", "prefer":
			c.settings["sslmode"] = "require"
		case "allow", "disable":
			return fmt.Errorf("%s sets sslnegotiation=direct with a weaker sslmode than require, which %s refuses; use sslmode=require, verify-ca or verify-full (%s)",
				config.EnvDatabaseURL, tool, pgToolDocs)
		}
	}
	if c.settings["sslrootcert"] == "system" {
		c.settings["sslmode"] = "verify-full"
	}
	return nil
}

// refuseVerifyWithoutRoot refuses a derived sslmode of verify-ca or
// verify-full whose sslrootcert names no usable root, neither system
// nor an existing file: the app verifies with Go's system roots, but
// libpq refuses at connect time, after the audit entry. It runs after
// derivePgxMode, so sslrootcert=system (always verify-full) passes, and
// only where the connection uses TLS.
func (c *pgToolConn) refuseVerifyWithoutRoot(tool string) error {
	switch c.settings["sslmode"] {
	case "verify-ca", "verify-full":
	default:
		return nil
	}
	root := c.settings["sslrootcert"]
	if root == "system" || fileExists(root) {
		return nil
	}
	return fmt.Errorf("%s uses sslmode=verify-ca or verify-full without a root certificate, which %s refuses at connect time; "+
		"put a CA file into sslrootcert, or use sslrootcert=system for the system trust store (libpq 16 or newer) (%s)",
		config.EnvDatabaseURL, tool, pgToolDocs)
}

// refusePgToolInputs refuses what pgx reads for the app's connection but
// the tool cannot get: a TLS or authentication variable of the process
// that the connection string does not override, a service, a client key
// password, and an ssl key that is not the URL alias ssl=true.
func refusePgToolInputs(tool string, given map[string]string, environ []string) error {
	env := map[string]string{}
	for _, kv := range environ {
		name, value, ok := strings.Cut(kv, "=")
		if _, seen := env[name]; ok && !seen {
			env[name] = value // the first counts, as for os.Getenv
		}
	}
	for _, k := range pgToolTLSKeys {
		if _, set := given[k.key]; env[k.env] != "" && !set {
			return fmt.Errorf("%s is set in the environment but would not reach %s; put %s into %s instead (%s)",
				k.env, tool, k.key, config.EnvDatabaseURL, pgToolDocs)
		}
	}
	for _, name := range pgToolRefusedEnv {
		if env[name] != "" {
			return fmt.Errorf("%s is set in the environment but cannot reach %s; unset it and put the settings into %s (%s)",
				name, tool, config.EnvDatabaseURL, pgToolDocs)
		}
	}
	for _, key := range pgToolRefusedKeys {
		if _, set := given[key]; set {
			return fmt.Errorf("%s sets %s, which cannot reach %s; put the settings into %s itself (%s)",
				config.EnvDatabaseURL, key, tool, config.EnvDatabaseURL, pgToolDocs)
		}
	}
	if _, set := given["ssl"]; set {
		return fmt.Errorf("%s sets ssl to something other than the URL alias ssl=true, which pgx and libpq read differently; use sslmode (%s)",
			config.EnvDatabaseURL, pgToolDocs)
	}
	return nil
}

// pgAttemptHosts are the hosts and ports of cfg's connection attempts in
// their order: the primary config, then its fallbacks. The repeat of a
// host for the TLS fallback of sslmode prefer or allow is one entry, as
// libpq tries both for each host itself.
func pgAttemptHosts(cfg *pgconn.Config) (hosts, ports []string) {
	var lastHost string
	var lastPort uint16
	for i, a := range pgAttempts(cfg) {
		if i > 0 && a.Host == lastHost && a.Port == lastPort {
			continue
		}
		hosts = append(hosts, a.Host)
		ports = append(ports, strconv.Itoa(int(a.Port)))
		lastHost, lastPort = a.Host, a.Port
	}
	return hosts, ports
}

// pgAttempts is the ordered list of cfg's connection attempts.
func pgAttempts(cfg *pgconn.Config) []*pgconn.FallbackConfig {
	return append([]*pgconn.FallbackConfig{{Host: cfg.Host, Port: cfg.Port, TLSConfig: cfg.TLSConfig}}, cfg.Fallbacks...)
}

// env is the whole environment of the tool: the allowlisted variables of
// environ (config.ChildEnv), then the libpq variables of c, every TLS key
// and PGGSSENCMODE included, so no setting depends on the libpq version's
// own defaults. Only an empty value is left out:
//   - require_auth empty is no restriction, the same in every supported
//     libpq (14 and 15 do not know the key, 16 and newer default to it);
//   - a certificate file is empty only without HOME on a connection
//     without TLS (with TLS, refuseHomeDefaults refuses), where libpq
//     does not read it; sslkey is additionally empty where a lone
//     default key is dropped, whatever the mode;
//   - a lone default key is dropped from the settings
//     (dropLoneDefaultKey), whatever the mode: the app ignores it, and
//     libpq reads a key only with a certificate.
//
// The certificate files are named as paths whether they exist or not:
// libpq of every supported version reads a named root or client
// certificate that does not exist as none (and refuses verify-ca and
// verify-full without a root certificate), as pgx reads the missing
// default file; checkString spells such a path as empty.
func (c *pgToolConn) env(environ []string) []string {
	var libpq []string
	for _, k := range append(append([]struct{ key, env string }{}, pgToolConnKeys...), pgToolTLSKeys...) {
		if v, ok := c.settings[k.key]; ok && v != "" {
			libpq = append(libpq, k.env+"="+v)
		}
	}
	for _, k := range pgToolFixedKeys {
		if v, ok := c.settings[k.key]; ok {
			libpq = append(libpq, k.env+"="+v)
		}
	}
	return config.ChildEnv(environ, pgToolEnvNames, libpq...)
}

// checkString is c as a keyword/value connection string that names every
// key the cross-check compares, with the values env gives the tools; a
// certificate file that does not exist is spelled empty, as pgx reads a
// named missing file as an error but the missing default file as none. As
// the connection string wins over the environment key by key, no variable
// of the process can change its parse. The password is left out; the
// cross-check does not compare it.
func (c *pgToolConn) checkString() string {
	var b strings.Builder
	write := func(key, value string) {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(key + "=" + quoteConnValue(value))
	}
	for _, k := range pgToolConnKeys {
		if k.key != "password" {
			write(k.key, c.settings[k.key])
		}
	}
	for _, k := range pgToolTLSKeys {
		write(k.key, checkValue(k.key, c.settings[k.key]))
	}
	return b.String()
}

// checkValue is the value of key in checkString for the value v the tools
// get: a certificate file that does not exist is empty.
func checkValue(key, v string) string {
	switch key {
	case "sslrootcert", "sslcert", "sslkey":
		if v != "" && v != "system" && !fileExists(v) {
			return ""
		}
	}
	return v
}

// libpqTLSDefaults are the values pgx takes for a TLS key the connection
// string does not set: the fixed defaults, and the certificate files under
// HOME/.postgresql, where pgx looks (os.UserHomeDir), as paths whether
// they exist or not. homeOK is false without HOME; the files are empty
// then.
func libpqTLSDefaults() (d map[string]string, homeOK bool) {
	d = map[string]string{
		"sslmode": "prefer", "sslrootcert": "", "sslcert": "", "sslkey": "", "sslsni": "1",
		"sslnegotiation": "postgres", "sslcertmode": "allow", "target_session_attrs": "any", "channel_binding": "prefer", "require_auth": "",
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return d, false
	}
	dir := filepath.Join(home, ".postgresql")
	d["sslrootcert"] = filepath.Join(dir, "root.crt")
	d["sslcert"], d["sslkey"] = filepath.Join(dir, "postgresql.crt"), filepath.Join(dir, "postgresql.key")
	return d, true
}

// quoteConnValue quotes a value of a keyword/value connection string.
func quoteConnValue(v string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

// minLibpq is the oldest libpq major version that knows every setting of
// c, and the setting that needs it. Older versions ignore these settings
// without an error. The values count, not the keys.
func (c *pgToolConn) minLibpq() (int, string) {
	switch {
	case c.settings["sslnegotiation"] == "direct":
		return 17, "sslnegotiation=direct"
	case c.settings["require_auth"] != "":
		return 16, "require_auth"
	case c.settings["sslcertmode"] != "allow":
		// disable or require; older versions always send a certificate
		// they have and never insist on one.
		return 16, "sslcertmode"
	case c.settings["sslrootcert"] == "system":
		return 16, "sslrootcert=system"
	}
	return 0, ""
}

// comparePgConfigs reports the first setting in which the tools' parse
// differs from the app's: the ordered list of connection attempts (host,
// port and TLS of each, so sslmode prefer, which adds a plaintext attempt,
// never passes for require; with TLS also the client certificate the
// attempt sends, pgxSentClientCert), then the settings of the whole
// connection. The error names the setting, never a value.
func comparePgConfigs(app, tools *pgconn.Config) error {
	a, t := pgAttempts(app), pgAttempts(tools)
	if len(a) != len(t) {
		return fmt.Errorf("the number of connection attempts differs (%d, the app %d)", len(t), len(a))
	}
	for i := range a {
		if a[i].Host != t[i].Host || a[i].Port != t[i].Port {
			return fmt.Errorf("the host or port of connection attempt %d differs", i+1)
		}
		if what := compareTLS(a[i].TLSConfig, t[i].TLSConfig); what != "" {
			return fmt.Errorf("the TLS of connection attempt %d differs (%s)", i+1, what)
		}
		if a[i].TLSConfig == nil {
			continue
		}
		ac, aErr := pgxSentClientCert(app, i)
		tc, tErr := pgxSentClientCert(tools, i)
		switch {
		case aErr != nil || tErr != nil:
			// The causes name files; the error names no value.
			return fmt.Errorf("the client certificate of connection attempt %d cannot be loaded", i+1)
		case !slices.EqualFunc(ac, tc, bytes.Equal):
			return fmt.Errorf("the TLS of connection attempt %d differs (client certificate)", i+1)
		}
	}
	switch {
	case app.User != tools.User:
		return errors.New("the user differs")
	case app.Database != tools.Database:
		return errors.New("the database differs")
	case sslNegotiation(app.SSLNegotiation) != sslNegotiation(tools.SSLNegotiation):
		return errors.New("sslnegotiation differs")
	case app.ChannelBinding != tools.ChannelBinding:
		return errors.New("channel_binding differs")
	case app.RequireAuth != tools.RequireAuth:
		return errors.New("require_auth differs")
	case app.SSLCertMode != tools.SSLCertMode:
		return errors.New("sslcertmode differs")
	case funcPointer(app.ValidateConnect) != funcPointer(tools.ValidateConnect):
		return errors.New("target_session_attrs differs")
	}
	return nil
}

// compareTLS names what differs between two TLS configs of an attempt.
func compareTLS(a, t *tls.Config) string {
	switch {
	case (a == nil) != (t == nil):
		return "TLS on or off"
	case a == nil:
		return ""
	case a.InsecureSkipVerify != t.InsecureSkipVerify:
		return "certificate verification"
	case (a.VerifyPeerCertificate == nil) != (t.VerifyPeerCertificate == nil):
		return "certificate chain verification"
	case a.ServerName != t.ServerName:
		return "server name"
	case !a.RootCAs.Equal(t.RootCAs):
		return "root certificates"
	case !slices.Equal(a.NextProtos, t.NextProtos):
		return "ALPN"
	}
	return ""
}

// pgxProbeLimit bounds pgxSentClientCert, which only fails to return in
// time through a bug: both ends are in this process.
const pgxProbeLimit = 30 * time.Second

// errPgxProbeDone stops pgx's connect after the TLS handshake.
var errPgxProbeDone = errors.New("probe done")

// pgxSentClientCert is the certificate chain (DER) that connection attempt
// i of cfg sends to a server that asks for a client certificate, nil for
// none. It runs pgx's own connect (pgconn.ConnectConfig) on a copy of cfg
// against a TLS server in this process, over net.Pipe, and stops right
// after the TLS handshake, before any PostgreSQL message: no network, no
// DNS. So it sees what pgx sends however pgx supplies the certificate
// (TLSConfig.Certificates up to pgx 5.12; since 5.13 a loader that reads
// the sslcert and sslkey files at each handshake and is not visible in
// the config) and after sslcertmode. The probe server's certificate is
// throwaway, so the copy's attempt does not verify it; the verification
// settings are compared in compareTLS.
func pgxSentClientCert(cfg *pgconn.Config, i int) ([][]byte, error) {
	c := cfg.Copy()
	at := pgAttempts(c)[i]
	if at.TLSConfig == nil {
		return nil, nil
	}
	// In place: pgx keys its loader by this *tls.Config of the copy.
	at.TLSConfig.InsecureSkipVerify = true
	at.TLSConfig.VerifyPeerCertificate = nil
	at.TLSConfig.VerifyConnection = nil
	c.Host, c.Port, c.TLSConfig, c.Fallbacks = at.Host, at.Port, at.TLSConfig, nil
	c.ConnectTimeout = 0
	c.LookupFunc = func(context.Context, string) ([]string, error) { return []string{at.Host}, nil }
	serverCert, err := pgxProbeServerCert()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgxProbeLimit)
	defer cancel()
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	deadline, _ := ctx.Deadline()
	_ = client.SetDeadline(deadline)
	_ = server.SetDeadline(deadline)
	type result struct {
		chain [][]byte
		err   error
	}
	served := make(chan result, 1)
	direct := c.SSLNegotiation == "direct"
	go func() {
		chain, err := pgxProbeServe(ctx, server, serverCert, direct)
		served <- result{chain, err}
	}()
	dialed := false
	c.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		if dialed {
			return nil, errors.New("the probe dials once")
		}
		dialed = true
		return client, nil
	}
	handshakeErr := errors.New("the probe reached no TLS handshake")
	c.AfterNetConnect = func(ctx context.Context, _ *pgconn.Config, conn net.Conn) (net.Conn, error) {
		if tc, ok := conn.(*tls.Conn); ok {
			handshakeErr = tc.HandshakeContext(ctx)
		}
		// pgx closes what this returns: the pipe itself, as a TLS close
		// would write an alert that nobody reads.
		return client, errPgxProbeDone
	}
	if conn, err := pgconn.ConnectConfig(ctx, c); err == nil {
		_ = conn.Close(ctx)
		return nil, errors.New("the probe connected")
	}
	if handshakeErr != nil {
		_ = server.Close()
		<-served
		return nil, handshakeErr
	}
	r := <-served
	return r.chain, r.err
}

// pgxProbeServe answers pgx's SSLRequest, unless the negotiation is
// direct, and completes a TLS handshake that asks for a client
// certificate; it returns the chain the client sent. Over net.Pipe a
// write waits until the peer reads: the server's TLS writes are queued
// (pgxProbeServerConn), so a client that stops reading in the middle of
// the server's flight to send an alert does not block both sides; and
// there are no session tickets, which the client, done after its
// handshake, would never read. ctx ends the handshake when it is done.
func pgxProbeServe(ctx context.Context, raw net.Conn, cert tls.Certificate, direct bool) ([][]byte, error) {
	defer raw.Close() // not the TLS close, which would write an alert
	if !direct {
		req := make([]byte, 8)
		if _, err := io.ReadFull(raw, req); err != nil {
			return nil, err
		}
		if !bytes.Equal(req, []byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}) { // length 8, code 80877103
			return nil, errors.New("the probe got no SSLRequest")
		}
		if _, err := raw.Write([]byte{'S'}); err != nil {
			return nil, err
		}
	}
	queued := newPgxProbeServerConn(raw)
	defer close(queued.queue) // before raw.Close, which ends a blocked write
	ts := tls.Server(queued, &tls.Config{
		Certificates:           []tls.Certificate{cert},
		ClientAuth:             tls.RequestClientCert,
		NextProtos:             []string{"postgresql"},
		SessionTicketsDisabled: true,
	})
	if err := ts.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	var chain [][]byte
	for _, c := range ts.ConnectionState().PeerCertificates {
		chain = append(chain, c.Raw)
	}
	return chain, nil
}

// pgxProbeServerConn is the probe server's end of the pipe with queued
// writes: Write returns at once, one goroutine writes in order, and drops
// the rest once a write fails (the client closed its end).
type pgxProbeServerConn struct {
	net.Conn
	queue chan []byte
}

func newPgxProbeServerConn(c net.Conn) *pgxProbeServerConn {
	s := &pgxProbeServerConn{Conn: c, queue: make(chan []byte, 64)}
	go func() {
		for b := range s.queue {
			if _, err := c.Write(b); err != nil {
				for range s.queue { //nolint:revive // drain until the server is done
				}
				return
			}
		}
	}()
	return s
}

func (s *pgxProbeServerConn) Write(b []byte) (int, error) {
	s.queue <- bytes.Clone(b)
	return len(b), nil
}

// pgxProbeServerCert is the probe server's self-signed certificate, made
// once per process.
var pgxProbeServerCert = sync.OnceValues(func() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "keepia-archive pg tool probe"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
})

// sslNegotiation reads pgx's empty default as libpq's "postgres".
func sslNegotiation(v string) string {
	if v == "" {
		return "postgres"
	}
	return v
}

// funcPointer identifies a ValidateConnect function: pgx sets one of its
// exported ValidateConnectTargetSessionAttrs* functions, or none.
func funcPointer(f pgconn.ValidateConnectFunc) uintptr {
	if f == nil {
		return 0
	}
	return reflect.ValueOf(f).Pointer()
}

// pgTool is pg_dump or pg_restore, found and checked, with the environment
// it runs with.
type pgTool struct {
	Path     string
	Env      []string
	Database string // for pg_restore --dbname
}

// findPgTool resolves the connection of tool (pg_dump or pg_restore),
// finds it in PATH and checks its version (checkPgTool), before the
// command logs, decrypts or writes anything. composeUse is the ./ka
// command that runs it in the database container.
func findPgTool(ctx context.Context, a *app, tool, composeUse string) (*pgTool, error) {
	conn, err := resolvePgToolConn(tool, a.cfg.DatabaseURL, os.Environ())
	if err != nil {
		return nil, err
	}
	path, err := exec.LookPath(tool)
	if err != nil {
		return nil, fmt.Errorf("%s not found; install the PostgreSQL client tools, or with Docker Compose use %s", tool, composeUse)
	}
	major, err := a.store.ServerMajorVersion(ctx)
	if err != nil {
		return nil, err
	}
	return checkPgTool(ctx, tool, path, conn, major)
}

// checkPgTool runs the tool at path with --version in the environment of
// conn and refuses a tool older than the server or than a setting of conn
// needs.
func checkPgTool(ctx context.Context, tool, path string, conn *pgToolConn, serverMajor int) (*pgTool, error) {
	env := conn.env(os.Environ())
	version, err := pgCommand(ctx, path, env, "--version").Output()
	if err != nil {
		return nil, fmt.Errorf("%s --version: %w", tool, err)
	}
	major, err := pgDumpMajor(string(version))
	if err != nil {
		return nil, err
	}
	if major < serverMajor {
		return nil, fmt.Errorf("%s is version %d, the server %d: install %s %d or newer", tool, major, serverMajor, tool, serverMajor)
	}
	if need, setting := conn.minLibpq(); major < need {
		return nil, fmt.Errorf("%s is version %d, but %s in %s needs %d or newer (older versions ignore it): install %s %d or newer",
			tool, major, setting, config.EnvDatabaseURL, need, tool, need)
	}
	return &pgTool{Path: path, Env: env, Database: conn.settings["dbname"]}, nil
}

// connStringSettings reads the keys of a connection string as pgx and
// libpq do (the last occurrence of a key wins, keyword/value values may be
// quoted and escaped), for the TLS and authentication keys. A URL's ssl=true
// is pgx's alias for sslmode=require where it comes after the last
// sslmode; any other ssl value stays under "ssl". Host, port, user and
// database are not read here: they come from the app's parse.
func connStringSettings(s string) (map[string]string, error) {
	if strings.IndexByte(s, 0) >= 0 {
		return nil, errors.New("forbidden NUL byte in connection string")
	}
	if strings.HasPrefix(s, "postgres://") || strings.HasPrefix(s, "postgresql://") {
		return urlQuerySettings(s)
	}
	return keywordValueSettings(s)
}

// urlQuerySettings reads the query parameters of a connection URI, which
// start at the first "?" after the user info and the host list, as in
// pgx's parseURLSettings.
func urlQuerySettings(s string) (map[string]string, error) {
	p, ok := strings.CutPrefix(s, "postgresql://")
	if !ok {
		p, _ = strings.CutPrefix(s, "postgres://")
	}
	if i := strings.IndexAny(p, "@/"); i >= 0 && p[i] == '@' {
		p = p[i+1:]
	}
	for {
		if strings.HasPrefix(p, "[") {
			end := strings.IndexByte(p, ']')
			if end < 0 {
				return nil, errors.New("unterminated IPv6 host address in URI")
			}
			p = p[end+1:]
		} else {
			i := strings.IndexAny(p, ":/?,")
			if i < 0 {
				i = len(p)
			}
			p = p[i:]
		}
		if strings.HasPrefix(p, ":") {
			i := strings.IndexAny(p[1:], "/?,")
			if i < 0 {
				i = len(p) - 1
			}
			p = p[1+i:]
		}
		if !strings.HasPrefix(p, ",") {
			break
		}
		p = p[1:]
	}
	if strings.HasPrefix(p, "/") {
		i := strings.IndexByte(p, '?')
		if i < 0 {
			i = len(p)
		}
		p = p[i:]
	}
	settings := map[string]string{}
	query, ok := strings.CutPrefix(p, "?")
	if !ok {
		return settings, nil
	}
	sslWasLast := false
	for _, pair := range strings.Split(query, "&") {
		rawKey, rawValue, found := strings.Cut(pair, "=")
		if !found || strings.IndexByte(rawValue, '=') >= 0 {
			return nil, errors.New("malformed URI query parameter")
		}
		key, err := uriDecode(rawKey)
		if err != nil {
			return nil, err
		}
		value, err := uriDecode(rawValue)
		if err != nil {
			return nil, fmt.Errorf("the value of %s: %w", key, err)
		}
		if key == "dbname" {
			key = "database"
		}
		switch key {
		case "ssl":
			sslWasLast = true
		case "sslmode":
			sslWasLast = false
		}
		settings[key] = value
	}
	if settings["ssl"] == "true" {
		delete(settings, "ssl")
		if sslWasLast {
			settings["sslmode"] = "require"
		}
	}
	return settings, nil
}

// uriDecode percent-decodes a URI component as libpq does: leading and
// trailing spaces are skipped, a space inside is an error, and so is %00.
// Its errors never quote the component.
func uriDecode(raw string) (string, error) {
	t := strings.Trim(raw, " ")
	if strings.IndexByte(t, ' ') >= 0 {
		return "", errors.New("unexpected space in URI component")
	}
	var b strings.Builder
	for i := 0; i < len(t); i++ {
		if t[i] != '%' {
			b.WriteByte(t[i])
			continue
		}
		if i+2 >= len(t) {
			return "", errors.New("invalid percent-encoding in URI component")
		}
		c, err := strconv.ParseUint(t[i+1:i+3], 16, 8)
		if err != nil || c == 0 {
			return "", errors.New("invalid percent-encoding in URI component")
		}
		b.WriteByte(byte(c))
		i += 2
	}
	return b.String(), nil
}

// keywordValueSettings reads a keyword/value connection string as pgx's
// parseKeywordValueSettings does: values may be single-quoted, a backslash
// takes the next character literally, and the last occurrence wins.
func keywordValueSettings(s string) (map[string]string, error) {
	const spaces = " \t\n\r\v\f"
	settings := map[string]string{}
	s = strings.TrimLeft(s, spaces)
	for s != "" {
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			return nil, errors.New("invalid keyword/value connection string")
		}
		key := strings.Trim(s[:eq], spaces)
		if key == "" || strings.ContainsAny(key, spaces) {
			return nil, errors.New("invalid keyword/value connection string")
		}
		s = strings.TrimLeft(s[eq+1:], spaces)
		var val strings.Builder
		if strings.HasPrefix(s, "'") {
			i := 1
			for ; i < len(s) && s[i] != '\''; i++ {
				if s[i] == '\\' {
					i++
					if i == len(s) {
						break
					}
				}
				val.WriteByte(s[i])
			}
			if i >= len(s) {
				return nil, errors.New("unterminated quoted string in connection string")
			}
			s = s[i+1:]
		} else {
			i := 0
			for ; i < len(s) && !strings.ContainsRune(spaces, rune(s[i])); i++ {
				if s[i] == '\\' {
					i++
					if i == len(s) {
						break
					}
				}
				val.WriteByte(s[i])
			}
			s = s[min(i, len(s)):]
		}
		s = strings.TrimLeft(s, spaces)
		if key == "dbname" {
			key = "database"
		}
		if key == "user" && val.Len() == 0 {
			continue
		}
		settings[key] = val.String()
	}
	return settings, nil
}
