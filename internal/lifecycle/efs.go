package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

type credentialFile struct {
	Path         string
	Mode         fs.FileMode
	Size         int64
	Modified     time.Time
	UID, GID     uint32
	SHA256, Link string
}

// CredentialInventory inventories file metadata and hashes without returning
// credential contents or loading provider CLIs. Callers must enforce owned,
// read-only mounts and access without IAM ClientWrite; restore qualification
// must use a separate restored root.
func CredentialInventory(ctx context.Context, root string) ([]credentialFile, error) {
	info, e := os.Lstat(root)
	if e != nil {
		return nil, errors.New("credential inventory root could not be read")
	}
	if !info.IsDir() {
		return nil, errors.New("credential inventory root must be a directory")
	}
	result := []credentialFile{}
	e = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return errors.New("credential filesystem inventory could not be read")
		}
		if e := ctx.Err(); e != nil {
			return e
		}
		if path == root {
			return nil
		}
		info, e := entry.Info()
		if e != nil {
			return errors.New("credential file metadata could not be read")
		}
		relative, e := filepath.Rel(root, path)
		if e != nil {
			return e
		}
		record := credentialFile{Path: relative, Mode: info.Mode(), Size: info.Size(), Modified: info.ModTime().UTC()}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			record.UID = stat.Uid
			record.GID = stat.Gid
		}
		switch {
		case info.Mode().IsRegular():
			f, e := os.Open(path)
			if e != nil {
				return errors.New("credential file content could not be read")
			}
			h := sha256.New()
			_, e = io.Copy(h, f)
			closeErr := f.Close()
			if e != nil || closeErr != nil {
				return errors.New("credential file hash could not be confirmed")
			}
			record.SHA256 = hex.EncodeToString(h.Sum(nil))
		case info.Mode()&fs.ModeSymlink != 0:
			record.Link, e = os.Readlink(path)
			if e != nil {
				return errors.New("credential symlink provenance could not be read")
			}
		case info.IsDir():
		default:
			return errors.New("unsupported credential filesystem entry; preservation cannot be confirmed")
		}
		result = append(result, record)
		return nil
	})
	return result, e
}
func RunEFS(ctx context.Context, a *AWS, getenv func(string) string) error {
	st, e := a.Store.Read(ctx)
	if e != nil {
		return e
	}
	o := st.Operation
	mode, id, key := getenv("MAR_SQL_MODE"), getenv("MAR_LIFECYCLE_OPERATION"), getenv("MAR_SQL_RECEIPT")
	if o == nil || o.ID != id || !o.Hold || o.Cancel || st.AdmissionOpen || st.WritersOpen {
		return errors.New("credential probe lacks held quiesced operation ownership")
	}
	if (mode != "efs-baseline" || o.Phase != "backup") && (mode != "efs-verify" || o.Phase != "verify") {
		return errors.New("credential probe is outside its approved phase")
	}
	files, e := CredentialInventory(ctx, "/var/lib/mar/lifecycle-credentials")
	if e != nil {
		return e
	}
	if mode == "efs-verify" {
		raw, e := a.Cache.Read(ctx, o.Native["efs-baseline"], 16<<20)
		if e != nil {
			return e
		}
		var before []credentialFile
		if json.Unmarshal(raw, &before) != nil || fingerprint(before) != fingerprint(files) {
			return errors.New("raw provider credential content or provenance changed; maintenance remains closed")
		}
	}
	_, e = a.Cache.Write(ctx, key, files)
	return e
}
