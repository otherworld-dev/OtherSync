package transport

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// QuotaInfo is the signed-in user's storage usage, from the OCS provisioning
// self endpoint. Total/Free reflect the effective quota (or the filesystem when
// no quota is set); Limit is the configured quota in bytes (< 0 = unlimited).
type QuotaInfo struct {
	Free     int64   `json:"free"`
	Used     int64   `json:"used"`
	Total    int64   `json:"total"`
	Relative float64 `json:"relative"` // percent used (0–100)
	Limit    int64   `json:"quota"`    // configured quota; -3 = default/unlimited
}

// ResolveUserID asks the server for the signed-in user's ID (OCS cloud/user)
// and makes every DAV path use it from then on. Call it once, before the
// client is shared: paths built before it still name the login.
//
// Nextcloud's own clients do the same. A login name is only a way to sign
// in: someone who signs in with their email address has a different user ID,
// and from Nextcloud 35.0.4 /remote.php/dav/files/<email> is a 404 (GitHub #41).
// On an error the login name stays in use, which is right for most accounts.
func (c *Client) ResolveUserID(ctx context.Context) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	if err := c.getOCS(ctx, "cloud/user", &out); err != nil {
		return "", fmt.Errorf("look up user ID: %w", err)
	}
	id := strings.TrimSpace(out.ID)
	if id == "" {
		return "", errors.New("look up user ID: the server gave no user ID")
	}
	c.SetUserID(id)
	return id, nil
}

// SetUserID makes the DAV paths use id (one already looked up). "" is ignored.
func (c *Client) SetUserID(id string) {
	if id != "" {
		c.userID.Store(&id)
	}
}

// UserQuota fetches the current user's storage usage via OCS cloud/user.
func (c *Client) UserQuota(ctx context.Context) (QuotaInfo, error) {
	var out struct {
		Quota QuotaInfo `json:"quota"`
	}
	if err := c.getOCS(ctx, "cloud/user", &out); err != nil {
		return QuotaInfo{}, err
	}
	return out.Quota, nil
}
