package gateway

import (
	"context"
	"os"
)

func (g *Gateway) Backup(ctx context.Context, path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	_, err = g.db.ExecContext(ctx, "VACUUM INTO ?", path)
	if err != nil {
		_ = os.Remove(path)
	}
	if err != nil {
		return err
	}

	snapshot, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer snapshot.Close()
	return snapshot.Sync()
}
