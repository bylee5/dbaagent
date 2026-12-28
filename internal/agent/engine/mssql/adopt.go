package mssql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// Opener decrypts a job secret sealed to the agent's job key.
type Opener interface {
	Open(armored string) ([]byte, error)
}

// Adopt is the mssql_adopt job (docs/windows-mssql.md 5.1): with an administrator login given
// once, it creates (or resets) dba_agent as sysadmin. The password is escrowed before it is
// set, and the administrator's password is used in memory only.
type Adopt struct {
	Engine *Engine
	Key    Opener
}

func (h Adopt) params(j api.Job) (api.MSSQLAdoptParams, api.MSSQLAdminLogin, error) {
	var p api.MSSQLAdoptParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, api.MSSQLAdminLogin{}, fmt.Errorf("params: %w", err)
	}
	if p.Admin == "" {
		return p, api.MSSQLAdminLogin{}, errors.New("params.admin (the sealed administrator login) is required: use dbactl mssql adopt")
	}
	b, err := h.Key.Open(p.Admin)
	if err != nil {
		return p, api.MSSQLAdminLogin{}, err
	}
	var a api.MSSQLAdminLogin
	if err := json.Unmarshal(b, &a); err != nil || a.User == "" || a.Password == "" {
		return p, a, errors.New("params.admin: not a sealed {user, password}")
	}
	return p, a, nil
}

// admin connects with the administrator login and checks what adopting needs.
func (h Adopt) admin(ctx context.Context, j api.Job) (*sql.DB, Found, string, error) {
	p, a, err := h.params(j)
	if err != nil {
		return nil, Found{}, "", err
	}
	e := *h.Engine
	if p.Instance != "" {
		e.Instance = p.Instance
	}
	f, err := e.Pick()
	if err != nil {
		return nil, f, "", err
	}
	addr, err := e.Address(f)
	if err != nil {
		return nil, f, "", err
	}
	db, err := open(ctx, DSN(addr, a.User, a.Password, ""))
	if err != nil {
		return nil, f, "", fmt.Errorf("connect as %s to %s: %w", a.User, addr, err)
	}
	info, err := Info(ctx, db)
	if err != nil {
		db.Close()
		return nil, f, "", err
	}
	if info.IntegratedOnly {
		db.Close()
		return nil, f, "", errors.New("the instance accepts Windows logins only: switch it to mixed mode (SQL Server and Windows authentication) and restart it")
	}
	var sa int
	if err := db.QueryRowContext(ctx, `SELECT IS_SRVROLEMEMBER('sysadmin')`).Scan(&sa); err != nil || sa != 1 {
		db.Close()
		return nil, f, "", fmt.Errorf("%s is not a sysadmin: it cannot create %s", a.User, Login)
	}
	if a.User == Login {
		db.Close()
		return nil, f, "", fmt.Errorf("give another administrator login than %s", Login)
	}
	return db, f, addr, nil
}

func (h Adopt) Precheck(ctx context.Context, j api.Job, p jobrunner.Progress) error {
	p("checking the administrator login", 0)
	db, _, _, err := h.admin(ctx, j)
	if err != nil {
		return err
	}
	return db.Close()
}

func (h Adopt) Run(ctx context.Context, j api.Job, p jobrunner.Progress) (json.RawMessage, error) {
	if h.Engine.Lock != nil {
		h.Engine.Lock.Lock()
		defer h.Engine.Lock.Unlock()
	}
	db, f, addr, err := h.admin(ctx, j)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	v, created, err := makeAgentLogin(ctx, h.Engine, db, addr, p)
	if err != nil {
		return nil, err
	}
	agent, err := h.Engine.Open(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("connect as %s: %w", Login, err)
	}
	defer agent.Close()
	info, err := Info(ctx, agent)
	if err != nil {
		return nil, err
	}
	name := info.Instance
	if f.Name != "" {
		name = f.Name
	}
	return json.Marshal(api.MSSQLAdoptResult{Instance: name, Version: info.Label(), Edition: info.Edition,
		Login: Login, SecretVersion: v, Created: created})
}

func (h Adopt) Postcheck(ctx context.Context, _ api.Job, p jobrunner.Progress) error {
	p("connecting as "+Login, 0.9)
	db, err := h.Engine.Open(ctx, "")
	if err != nil {
		return err
	}
	defer db.Close()
	var sa int
	if err := db.QueryRowContext(ctx, `SELECT IS_SRVROLEMEMBER('sysadmin')`).Scan(&sa); err != nil {
		return err
	}
	if sa != 1 {
		return fmt.Errorf("%s is not a sysadmin", Login)
	}
	return nil
}

// makeAgentLogin creates (or resets) dba_agent as sysadmin over an administrator connection:
// the password is escrowed first (DESIGN 3.5.1), then set, then written to the account file.
func makeAgentLogin(ctx context.Context, e *Engine, db *sql.DB, addr string, p jobrunner.Progress) (version int, created bool, err error) {
	pw, err := password()
	if err != nil {
		return 0, false, err
	}
	p("escrowing the "+Login+" password", 0.2)
	v, err := e.Escrow.PutSecret(ctx, SecretName(Login), pw)
	if err != nil {
		return 0, false, fmt.Errorf("escrow: %w", err)
	}
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sys.server_principals WHERE name = @p1 AND type = 'S'`, Login).Scan(&exists); err != nil {
		return 0, false, err
	}
	p("creating the login "+Login, 0.5)
	stmt := "CREATE LOGIN " + quoteName(Login) + " WITH PASSWORD = " + quoteString(pw) +
		", CHECK_POLICY = OFF, CHECK_EXPIRATION = OFF, DEFAULT_DATABASE = [master]"
	if exists > 0 {
		stmt = "ALTER LOGIN " + quoteName(Login) + " WITH PASSWORD = " + quoteString(pw) +
			", CHECK_POLICY = OFF, CHECK_EXPIRATION = OFF; ALTER LOGIN " + quoteName(Login) + " ENABLE"
	}
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		return 0, false, fmt.Errorf("%s login: %w", Login, redact(err, pw))
	}
	if _, err := db.ExecContext(ctx, "ALTER SERVER ROLE [sysadmin] ADD MEMBER "+quoteName(Login)); err != nil {
		return 0, false, fmt.Errorf("sysadmin: %w", err)
	}
	p("writing the account file", 0.8)
	if err := WriteAccount(e.Secrets, Account{User: Login, Password: pw, Server: addr}); err != nil {
		return 0, false, err
	}
	return v, exists == 0, nil
}

// redact keeps a password out of an error a driver may have echoed the statement into.
func redact(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), secret, "***"))
}
