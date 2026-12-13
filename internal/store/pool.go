package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"modernc.org/sqlite"
)

// ErrUsed is returned when a single-use record was already used.
var ErrUsed = errors.New("already used")

// ErrExpired is returned when a record is past its expiry.
var ErrExpired = errors.New("expired")

// Machine statuses.
const (
	MachinePending  = "pending"
	MachineApproved = "approved"
	MachineRevoked  = "revoked"
)

// Invite is a one-time join token, stored only as a SHA-256.
type Invite struct {
	TokenHash []byte
	Name      string
	Approve   bool
	Created   time.Time
	Expires   time.Time
	Used      time.Time
	UsedBy    string
}

// Machine is an enrolled machine.
type Machine struct {
	ID          string
	Name        string
	Hostname    string
	Class       string
	Status      string
	Created     time.Time
	Approved    time.Time
	Revoked     time.Time
	CertSerial  string
	CertExpires time.Time
	LastSeen    time.Time
}

// Model is a model file registered in the coordinator's store.
type Model struct {
	Name    string
	SHA256  string
	Size    int64
	Path    string
	Created time.Time
}

// PoolStore is what the compute pool persists. It is a separate interface
// from Store so the gateway's storage contract stays as it is.
type PoolStore interface {
	CreateInvite(ctx context.Context, inv Invite) error
	// UseInvite marks the invite with this token hash used by machineID and
	// returns it. ErrNotFound, ErrUsed or ErrExpired when it cannot be used;
	// a token is never usable twice, even by concurrent callers.
	UseInvite(ctx context.Context, tokenHash []byte, machineID string, now time.Time) (Invite, error)

	CreateMachine(ctx context.Context, m Machine) error
	GetMachine(ctx context.Context, id string) (Machine, error)
	ListMachines(ctx context.Context) ([]Machine, error)
	// SetMachineStatus moves a machine to approved or revoked. Revoked is
	// final. ErrNotFound if there is no such machine.
	SetMachineStatus(ctx context.Context, id, status string, at time.Time) error
	SetMachineCert(ctx context.Context, id, serial string, expires time.Time) error
	TouchMachine(ctx context.Context, id, class, hostname string, at time.Time) error

	// PutModel registers or replaces a model by name.
	PutModel(ctx context.Context, m Model) error
	ListModels(ctx context.Context) ([]Model, error)
	GetModelByHash(ctx context.Context, sha256 string) (Model, error)
}

var _ PoolStore = (*SQLite)(nil)

func isConstraint(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code()&0xff == sqliteConstraint
}

// CreateInvite implements PoolStore.
func (s *SQLite) CreateInvite(ctx context.Context, inv Invite) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pool_invites (token_hash, name, approve, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?)`, inv.TokenHash, inv.Name, inv.Approve, fmtTime(inv.Created), fmtTime(inv.Expires))
	if isConstraint(err) {
		return ErrExists
	}
	return err
}

// UseInvite implements PoolStore.
func (s *SQLite) UseInvite(ctx context.Context, tokenHash []byte, machineID string, now time.Time) (Invite, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Invite{}, err
	}
	defer tx.Rollback()
	var inv Invite
	var created, expires string
	var used sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT token_hash, name, approve, created_at, expires_at, used_at
		FROM pool_invites WHERE token_hash = ?`, tokenHash).Scan(&inv.TokenHash, &inv.Name, &inv.Approve, &created, &expires, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return Invite{}, ErrNotFound
	}
	if err != nil {
		return Invite{}, err
	}
	if used.Valid {
		return Invite{}, ErrUsed
	}
	if inv.Created, err = parseTime(created); err != nil {
		return Invite{}, err
	}
	if inv.Expires, err = parseTime(expires); err != nil {
		return Invite{}, err
	}
	if !now.Before(inv.Expires) {
		return Invite{}, ErrExpired
	}
	res, err := tx.ExecContext(ctx, `UPDATE pool_invites SET used_at = ?, used_by = ? WHERE token_hash = ? AND used_at IS NULL`,
		fmtTime(now), machineID, tokenHash)
	if err != nil {
		return Invite{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return Invite{}, ErrUsed
	}
	inv.Used, inv.UsedBy = now.UTC(), machineID
	return inv, tx.Commit()
}

// CreateMachine implements PoolStore.
func (s *SQLite) CreateMachine(ctx context.Context, m Machine) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pool_machines
		(id, name, hostname, class, status, created_at, approved_at, cert_serial, cert_expires)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.Name, m.Hostname, m.Class, m.Status, fmtTime(m.Created), nullTime(m.Approved), m.CertSerial, nullTime(m.CertExpires))
	if isConstraint(err) {
		return ErrExists
	}
	return err
}

const machineColumns = `id, name, hostname, class, status, created_at, approved_at, revoked_at, cert_serial, cert_expires, last_seen`

func scanMachine(r scanner) (Machine, error) {
	var m Machine
	var created string
	var approved, revoked, certExp, seen sql.NullString
	if err := r.Scan(&m.ID, &m.Name, &m.Hostname, &m.Class, &m.Status, &created, &approved, &revoked, &m.CertSerial, &certExp, &seen); err != nil {
		return Machine{}, err
	}
	var err error
	if m.Created, err = parseTime(created); err != nil {
		return Machine{}, err
	}
	for _, p := range []struct {
		src sql.NullString
		dst *time.Time
	}{{approved, &m.Approved}, {revoked, &m.Revoked}, {certExp, &m.CertExpires}, {seen, &m.LastSeen}} {
		if p.src.Valid {
			if *p.dst, err = parseTime(p.src.String); err != nil {
				return Machine{}, err
			}
		}
	}
	return m, nil
}

// GetMachine implements PoolStore.
func (s *SQLite) GetMachine(ctx context.Context, id string) (Machine, error) {
	m, err := scanMachine(s.db.QueryRowContext(ctx, `SELECT `+machineColumns+` FROM pool_machines WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Machine{}, ErrNotFound
	}
	return m, err
}

// ListMachines implements PoolStore.
func (s *SQLite) ListMachines(ctx context.Context) ([]Machine, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+machineColumns+` FROM pool_machines ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Machine
	for rows.Next() {
		m, err := scanMachine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SetMachineStatus implements PoolStore.
func (s *SQLite) SetMachineStatus(ctx context.Context, id, status string, at time.Time) error {
	var q string
	switch status {
	case MachineApproved:
		q = `UPDATE pool_machines SET status = 'approved', approved_at = COALESCE(approved_at, ?) WHERE id = ? AND status != 'revoked'`
	case MachineRevoked:
		q = `UPDATE pool_machines SET status = 'revoked', revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`
	default:
		return errors.New("status must be approved or revoked")
	}
	res, err := s.db.ExecContext(ctx, q, fmtTime(at), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := s.GetMachine(ctx, id); err != nil {
			return err
		}
		return ErrUsed // approving a revoked machine
	}
	return nil
}

// SetMachineCert implements PoolStore.
func (s *SQLite) SetMachineCert(ctx context.Context, id, serial string, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pool_machines SET cert_serial = ?, cert_expires = ? WHERE id = ?`, serial, fmtTime(expires), id)
	return err
}

// TouchMachine implements PoolStore.
func (s *SQLite) TouchMachine(ctx context.Context, id, class, hostname string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pool_machines SET last_seen = ?, class = ?, hostname = ? WHERE id = ?`, fmtTime(at), class, hostname, id)
	return err
}

// PutModel implements PoolStore.
func (s *SQLite) PutModel(ctx context.Context, m Model) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pool_models (name, sha256, size, path, created_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET sha256 = excluded.sha256, size = excluded.size, path = excluded.path, created_at = excluded.created_at`,
		m.Name, m.SHA256, m.Size, m.Path, fmtTime(m.Created))
	return err
}

func scanModel(r scanner) (Model, error) {
	var m Model
	var created string
	if err := r.Scan(&m.Name, &m.SHA256, &m.Size, &m.Path, &created); err != nil {
		return Model{}, err
	}
	var err error
	m.Created, err = parseTime(created)
	return m, err
}

// ListModels implements PoolStore.
func (s *SQLite) ListModels(ctx context.Context) ([]Model, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, sha256, size, path, created_at FROM pool_models ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Model
	for rows.Next() {
		m, err := scanModel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetModelByHash implements PoolStore.
func (s *SQLite) GetModelByHash(ctx context.Context, sha string) (Model, error) {
	m, err := scanModel(s.db.QueryRowContext(ctx, `SELECT name, sha256, size, path, created_at FROM pool_models WHERE sha256 = ? LIMIT 1`, sha))
	if errors.Is(err, sql.ErrNoRows) {
		return Model{}, ErrNotFound
	}
	return m, err
}
