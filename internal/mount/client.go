package mount

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"time"
)

// ErrUnavailable is returned when no mountd is running (e.g. container without CAP_SYS_ADMIN).
var ErrUnavailable = errors.New("NFS-Mount-Helper nicht verfügbar (Container mit cap_add: SYS_ADMIN und als root starten)")

// Client talks to mountd.
type Client struct {
	Socket string
	Root   string
}

// Available reports whether the mountd socket exists.
func (c *Client) Available() bool {
	_, err := os.Stat(c.Socket)
	return err == nil
}

func (c *Client) call(ctx context.Context, req Request) (*Response, error) {
	if !c.Available() {
		return nil, ErrUnavailable
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	conn, err := d.DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer conn.Close()
	dl := time.Now().Add(3 * time.Minute)
	if t, ok := ctx.Deadline(); ok && t.Before(dl) {
		dl = t
	}
	_ = conn.SetDeadline(dl)
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return nil, err
	}
	var resp Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return nil, err
	}
	if !resp.OK {
		return &resp, errors.New(resp.Error)
	}
	return &resp, nil
}

// Mount mounts an NFS export for a repository id.
func (c *Client) Mount(ctx context.Context, id int64, server, export, version string, options []string) error {
	_, err := c.call(ctx, Request{Op: "mount", ID: id, Server: server, Export: export, Version: version, Options: options})
	return err
}

// Unmount unmounts a repository mount.
func (c *Client) Unmount(ctx context.Context, id int64) error {
	_, err := c.call(ctx, Request{Op: "unmount", ID: id})
	return err
}

// Mounted reports whether a repository mount is active.
func (c *Client) Mounted(id int64) bool {
	return IsMounted(Target(c.Root, id))
}
