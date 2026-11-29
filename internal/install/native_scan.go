package install

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"path"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// ScanPublicBase reads EVERY lower layer, so a later deletion/whiteout cannot
// hide a payload. Known pinned hashes catch matching raw binaries outside
// reserved paths. Non-directory entries under reserved provider/archive path
// components fail closed regardless of mode or version. Empty directory entries
// alone contain no payload.
func ScanPublicBase(ctx context.Context, img v1.Image) error {
	ls, err := img.Layers()
	if err != nil {
		return err
	}
	hashes := map[string]bool{}
	for _, t := range EmbeddedNativeRecipe().Providers {
		hashes[t.SHA256] = true
		if t.PayloadSHA256 != "" {
			hashes[t.PayloadSHA256] = true
		}
	}
	forbidden := map[string]bool{"codex": true, "claude": true, "agy": true, "antigravity": true, "grok": true, "muse": true, "codex.tgz": true, "agy.tgz": true}
	for _, l := range ls {
		rc, err := l.Uncompressed()
		if err != nil {
			return err
		}
		tr := tar.NewReader(rc)
		for {
			if err = ctx.Err(); err != nil {
				rc.Close()
				return err
			}
			h, e := tr.Next()
			if e == io.EOF {
				break
			}
			if e != nil {
				rc.Close()
				return e
			}
			if h.Typeflag != tar.TypeDir {
				n := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
				reserved := strings.HasPrefix(n, "opt/providers/")
				for _, part := range strings.Split(n, "/") {
					reserved = reserved || forbidden[part]
				}
				if reserved {
					rc.Close()
					return errors.New("public base contains a native provider payload path")
				}
			}
			if h.Typeflag == tar.TypeReg {
				hash := sha256.New()
				if _, e = io.Copy(hash, tr); e != nil {
					rc.Close()
					return e
				}
				if hashes[hex.EncodeToString(hash.Sum(nil))] {
					rc.Close()
					return errors.New("public base contains native provider payload bytes")
				}
			}
		}
		rc.Close()
	}
	return nil
}
