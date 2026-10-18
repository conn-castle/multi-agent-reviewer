// Package browserinstall runs durable customer-owned setup in AWS CodeBuild.
// All release and setup state stays in customer AWS after the initial private
// download. The vendor service receives no AWS/GitHub configuration.
package browserinstall

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const vendorOrigin = "https://multiagentreviewer.com"
const maxBundleBytes int64 = 40 << 30

type downloadGrant struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

func downloadBundle(ctx context.Context, token, want, path string) error {
	req, err := http.NewRequestWithContext(ctx, "GET", vendorOrigin+"/api/installation-downloads/bundle", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("private download authorization unavailable (%T)", err)
	}
	defer response.Body.Close()
	// Recovery preconditions: docs/browser-installation.md#aws-execution-and-recovery.
	if response.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("private download authorization is invalid or expired (HTTP %d); download access lasts 8 hours; if the setup stack (MultiAgentReviewerSetup, or MarBrowserSetup for an older release) is ROLLBACK_COMPLETE, delete only that rolled-back setup stack, then open your saved installation in MAR and choose Retry installation; keep a successful setup stack and existing application configuration", response.StatusCode)
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("private download authorization failed (HTTP %d); installation downloads are unavailable or were rejected; inspect the workflow and build logs; for a temporary service failure, wait for service recovery, then if the setup stack is ROLLBACK_COMPLETE delete only that rolled-back setup stack and open your saved installation in MAR to choose Retry installation for fresh 8-hour download authorization; keep a successful setup stack and the separate application and storage stacks", response.StatusCode)
	}
	var grant downloadGrant
	if json.NewDecoder(io.LimitReader(response.Body, 16384)).Decode(&grant) != nil || grant.SHA256 != want || grant.Bytes <= 0 || grant.Bytes > maxBundleBytes {
		return fmt.Errorf("private release download response is invalid")
	}
	u, err := url.Parse(grant.URL)
	if err != nil || u.Scheme != "https" || u.User != nil || !strings.HasSuffix(u.Hostname(), ".amazonaws.com") {
		return fmt.Errorf("release download location is invalid")
	}
	req, err = http.NewRequestWithContext(ctx, "GET", grant.URL, nil)
	if err != nil {
		return err
	}
	client.Timeout = 2 * time.Hour
	response, err = client.Do(req)
	if err != nil {
		return fmt.Errorf("release transfer failed (%T)", err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return fmt.Errorf("release transfer failed (HTTP %d)", response.StatusCode)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(file, hash), io.LimitReader(response.Body, grant.Bytes+1))
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil || n != grant.Bytes || hex.EncodeToString(hash.Sum(nil)) != want {
		return fmt.Errorf("release checksum or transfer length verification failed")
	}
	return nil
}

func extractBundle(path, dest string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	reader := tar.NewReader(file)
	var total int64
	count := 0
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("release archive could not be read")
		}
		count++
		total += header.Size
		clean := filepath.Clean(header.Name)
		if count > 50000 || header.Size < 0 || total > maxBundleBytes || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("release archive path or size is invalid")
		}
		target := filepath.Join(dest, clean)
		switch header.Typeflag {
		case tar.TypeDir:
			if err = os.MkdirAll(target, 0700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return fmt.Errorf("release contains duplicate or unsafe files")
			}
			_, err = io.Copy(out, reader)
			closeErr := out.Close()
			if err != nil || closeErr != nil {
				return fmt.Errorf("release archive extraction failed")
			}
		default:
			return fmt.Errorf("release archive contains unsupported entries")
		}
	}
}
