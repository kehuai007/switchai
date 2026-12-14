package config

import (
	"database/sql"
	"sync"
	"time"

	"github.com/pquerna/otp/totp"
)

const (
	maxLoginFailures  = 5
	loginLockDuration = 30 * time.Minute
)

// Serialize the check, verification and update in the gateway. A separate
// mutex keeps login attempts off the routing/configuration lock.
var loginAttemptsMu sync.Mutex

// VerifyLoginCode keeps failures across restarts. After 30 minutes without a
// failure an incomplete streak expires. A lock has a fixed end time.
func (c *Config) VerifyLoginCode(ip, code string) (bool, error) {
	loginAttemptsMu.Lock()
	defer loginAttemptsMu.Unlock()
	now := time.Now()
	var failures int
	err := db.QueryRow("SELECT failures FROM login_attempts WHERE ip=? AND expires_at>?", ip, now.UnixMilli()).Scan(&failures)
	if err != nil && err != sql.ErrNoRows {
		return false, err
	}
	if failures >= maxLoginFailures {
		return false, nil
	}

	if totp.Validate(code, c.GetTOTPSecret()) {
		_, err = db.Exec("DELETE FROM login_attempts WHERE ip=? OR expires_at<=?", ip, now.UnixMilli())
		return err == nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("DELETE FROM login_attempts WHERE expires_at<=?", now.UnixMilli()); err != nil {
		return false, err
	}
	if _, err = tx.Exec(`INSERT INTO login_attempts(ip,failures,expires_at) VALUES(?,?,?)
 ON CONFLICT(ip) DO UPDATE SET failures=excluded.failures,expires_at=excluded.expires_at`, ip, failures+1, now.Add(loginLockDuration).UnixMilli()); err != nil {
		return false, err
	}
	return false, tx.Commit()
}
