package install

// Native acquisition is shared by the customer worker and release qualification.
// No native command executes here. Only checksum-verified bytes enter a layer.
import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

//go:embed native-tools.json
var nativeInventory []byte

var NativeTargets = slices.Clone(reviewsettings.Providers)

type NativeTool struct {
	Version       string            `json:"version"`
	URL           string            `json:"url"`
	SHA256        string            `json:"sha256"`
	Format        string            `json:"format"`
	Member        string            `json:"member"`
	Destination   string            `json:"destination"`
	Env           map[string]string `json:"env"`
	MaxDownload   int64             `json:"max_download_bytes"`
	MaxExtracted  int64             `json:"max_extracted_bytes"`
	MaxFiles      int               `json:"max_files"`
	PayloadSHA256 string            `json:"payload_sha256,omitempty"`
}
type NativeRecipe struct {
	Schema    int                   `json:"schema"`
	Providers map[string]NativeTool `json:"providers"`
}

func EmbeddedNativeRecipe() NativeRecipe {
	var r NativeRecipe
	if err := json.Unmarshal(nativeInventory, &r); err != nil {
		panic(err)
	}
	return r
}
func (r NativeRecipe) ID() string {
	raw, _ := json.Marshal(r)
	sum := sha256.Sum256(append([]byte("mar-native-layer/1\n"), raw...))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Validate future descriptors structurally, without comparing future pins to an
// older controller's embedded inventory. The target worker checks its own ID.
func (r NativeRecipe) Validate() error {
	if r.Schema != 1 || len(r.Providers) != len(NativeTargets) {
		return errors.New("native recipe schema/providers are invalid")
	}
	for _, p := range NativeTargets {
		t, ok := r.Providers[p]
		u, err := url.Parse(t.URL)
		official := false
		if err == nil && u.Scheme == "https" && u.User == nil && u.Fragment == "" && u.Port() == "" {
			switch p {
			case "codex":
				official = u.Host == "registry.npmjs.org" && u.Path == "/@openai/codex/-/codex-"+t.Version+"-linux-x64.tgz" && u.RawQuery == ""
			case "claude":
				official = u.Host == "downloads.claude.ai" && u.Path == "/claude-code-releases/"+t.Version+"/linux-x64/claude" && u.RawQuery == ""
			case "antigravity":
				official = u.Host == "storage.googleapis.com" && u.Path == "/antigravity-public/antigravity-cli/"+t.Version+"/linux-x64/cli_linux_x64.tar.gz" && u.RawQuery == ""
			case "grok":
				official = u.Host == "x.ai" && u.Path == "/cli/grok-"+t.Version+"-linux-x86_64" && u.RawQuery == ""
			case "muse":
				q := u.Query()
				official = u.Host == "lookaside.facebook.com" && u.Path == "/lookaside/muse/download/" && len(q) == 3 && q.Get("channel") == "muse" && q.Get("version") == t.Version && q.Get("file") == "muse-x86-linux"
			}
		}
		root := "/opt/providers/" + p + "/"
		if !ok || !official || !versionPattern.MatchString("v"+t.Version) || strings.ContainsAny(t.Version, "/\r\n\x00") || !digestPattern.MatchString("sha256:"+t.SHA256) || t.PayloadSHA256 != "" && !digestPattern.MatchString("sha256:"+t.PayloadSHA256) || t.MaxDownload <= 0 || t.MaxDownload > 1<<30 || t.MaxExtracted <= 0 || t.MaxExtracted > 2<<30 || t.MaxFiles < 1 || t.MaxFiles > 4096 || !strings.HasPrefix(t.Destination, root) || path.Clean(t.Destination) != t.Destination || (t.Format != "raw" && t.Format != "tar.gz") || (t.Format == "tar.gz" && !safeArchiveName(strings.TrimSuffix(t.Member, "/"))) || len(t.Env) == 0 {
			return fmt.Errorf("native recipe for %s is invalid", p)
		}
		for k, v := range t.Env {
			if k == "" || strings.ContainsAny(k, "=\x00\r\n") || strings.ContainsAny(v, "\x00\r\n") {
				return errors.New("native recipe environment is invalid")
			}
		}
	}
	return nil
}

// NativeDownloadError has authored text only. Raw redirects, bodies and URL
// errors are never suitable for logs/browser progress.
type NativeDownloadError struct {
	Code      string
	Transient bool
}

func (e *NativeDownloadError) Error() string { return "review tool acquisition: " + e.Code }
func nativeError(code string, transient bool) error {
	return &NativeDownloadError{Code: code, Transient: transient}
}
func NativeTransient(err error) bool {
	var preparation *ImagePreparationError
	if errors.As(err, &preparation) {
		return preparation.Retryable(NativeTransient)
	}
	var e *NativeDownloadError
	return errors.As(err, &e) && e.Transient
}

var unsafeNativeNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("2001:db8::/32"),
}

func publicIP(ip net.IP) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	if addr.Is6() && !netip.MustParsePrefix("2000::/3").Contains(addr) {
		return false
	}
	for _, prefix := range unsafeNativeNetworks {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}
func safeNativeURL(u *url.URL) bool {
	if u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	h := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return false
	}
	if ip := net.ParseIP(h); ip != nil {
		return publicIP(ip)
	}
	return true
}
func nativeHTTPClient() *http.Client {
	// No proxy, cookie jar, AWS transport, default credentials or environment.
	tr := &http.Transport{TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: 30 * time.Second, MaxIdleConns: 5}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, nativeError("unsafe_endpoint", false)
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, nativeError("dns_empty", true)
		}
		for _, ip := range ips {
			if !publicIP(ip.IP) {
				return nil, nativeError("unsafe_endpoint", false)
			}
		}
		d := net.Dialer{Timeout: 20 * time.Second}
		var last error
		for _, ip := range ips {
			c, e := d.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
			if e == nil {
				return c, nil
			}
			last = e
		}
		return nil, last
	}
	return &http.Client{Transport: tr, Timeout: 4 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		req.Header.Del("Authorization")
		req.Header.Del("Cookie")
		req.Header.Del("Proxy-Authorization")
		if len(via) > 5 || !safeNativeURL(req.URL) {
			return nativeError("unsafe_redirect", false)
		}
		return nil
	}}
}
func retryDelay(value string, attempt int, now time.Time) time.Duration {
	d := time.Second * time.Duration(1<<min(attempt, 5))
	if n, e := strconv.Atoi(value); e == nil && n >= 0 {
		d = time.Duration(min(n, 30)) * time.Second
	} else if t, e := http.ParseTime(value); e == nil && t.After(now) {
		d = min(t.Sub(now), 30*time.Second)
	}
	return min(d+time.Duration(rand.IntN(250))*time.Millisecond, 30*time.Second)
}
func nativeDownload(ctx context.Context, client *http.Client, t NativeTool, file string, progress func(string) error) error {
	for attempt := 0; attempt < 4; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		retryAfter, err := nativeDownloadOnce(ctx, client, t, file)
		if err == nil {
			if attempt > 0 && progress != nil {
				return progress("Preparing review tools")
			}
			return nil
		}
		if !NativeTransient(err) || attempt == 3 {
			return err
		}
		if progress != nil {
			if err := progress("Download interrupted. Retrying automatically."); err != nil {
				return err
			}
		}
		timer := time.NewTimer(retryDelay(retryAfter, attempt, time.Now()))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	panic("unreachable")
}
func nativeDownloadOnce(ctx context.Context, client *http.Client, t NativeTool, file string) (string, error) {
	u, err := url.Parse(t.URL)
	if err != nil || !safeNativeURL(u) {
		return "", nativeError("unsafe_url", false)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", t.URL, nil)
	if err != nil {
		return "", nativeError("invalid_url", false)
	}
	req.Header.Set("Accept-Encoding", "identity")
	response, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var n *NativeDownloadError
		if errors.As(err, &n) {
			return "", n
		}
		var ne net.Error
		// Certificate/protocol errors are permanent; retry only transport errors.
		if errors.As(err, &ne) && (ne.Timeout() || ne.Temporary()) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return "", nativeError("transport_interrupted", true)
		}
		var op *net.OpError
		if errors.As(err, &op) {
			return "", nativeError("transport_interrupted", true)
		}
		return "", nativeError("transport_rejected", false)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		transient := slices.Contains([]int{408, 429, 500, 502, 503, 504}, response.StatusCode)
		return response.Header.Get("Retry-After"), nativeError("http_"+strconv.Itoa(response.StatusCode), transient)
	}
	if response.ContentLength > t.MaxDownload {
		return "", nativeError("download_size_limit", false)
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(response.Body, t.MaxDownload+1))
	closeErr := f.Close()
	if n > t.MaxDownload {
		return "", nativeError("download_size_limit", false)
	}
	if copyErr != nil || response.ContentLength >= 0 && n != response.ContentLength {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", nativeError("download_interrupted", true)
	}
	if closeErr != nil {
		return "", closeErr
	}
	if hex.EncodeToString(h.Sum(nil)) != t.SHA256 {
		return "", nativeError("checksum_mismatch", false)
	}
	return "", nil
}

type nativeEntry struct {
	name, file, link string
	mode             int64
	size             int64
	kind             byte
}

func safeArchiveName(n string) bool {
	return n != "" && !strings.ContainsAny(n, "\\\x00") && !strings.HasPrefix(n, "/") && path.Clean(n) == n && n != ".." && !strings.HasPrefix(n, "../")
}
func nativeEntries(t NativeTool, archive, dir string) (map[string]nativeEntry, error) {
	entries := map[string]nativeEntry{}
	add := func(e nativeEntry) error {
		if _, ok := entries[e.name]; ok {
			return nativeError("duplicate_destination", false)
		}
		entries[e.name] = e
		return nil
	}
	if t.Format == "raw" {
		st, err := os.Stat(archive)
		if err != nil {
			return nil, err
		}
		if st.Size() <= 0 || st.Size() > t.MaxExtracted {
			return nil, nativeError("extraction_size_limit", false)
		}
		entries[strings.TrimPrefix(t.Destination, "/")] = nativeEntry{name: strings.TrimPrefix(t.Destination, "/"), file: archive, kind: tar.TypeReg, mode: 0555, size: st.Size()}
	} else {
		f, err := os.Open(archive)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, nativeError("invalid_gzip", false)
		}
		defer gz.Close()
		// Bound headers, padding and skipped bytes too, including gzip bombs.
		lr := &io.LimitedReader{R: gz, N: t.MaxExtracted + int64(t.MaxFiles)*4096 + 1}
		tr := tar.NewReader(lr)
		seen := map[string]bool{}
		var total int64
		count := 0
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, nativeError("invalid_archive", false)
			}
			count++
			n := strings.TrimSuffix(h.Name, "/")
			if count > t.MaxFiles || !safeArchiveName(n) || seen[n] || len(h.PAXRecords) > 0 && (h.PAXRecords["path"] != "" || h.PAXRecords["linkpath"] != "") {
				return nil, nativeError("unsafe_archive_member", false)
			}
			seen[n] = true
			if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir && h.Typeflag != tar.TypeSymlink {
				return nil, nativeError("archive_special_file", false)
			}
			total += h.Size
			if h.Size < 0 || total > t.MaxExtracted {
				return nil, nativeError("extraction_size_limit", false)
			}
			selected := n == t.Member || strings.HasSuffix(t.Member, "/") && strings.HasPrefix(n, t.Member)
			// Validate even unselected links; never allow absolute or archive-root escape.
			if h.Typeflag == tar.TypeSymlink && (h.Linkname == "" || path.IsAbs(h.Linkname) || strings.ContainsAny(h.Linkname, "\\\x00") || !safeArchiveName(path.Join(path.Dir(n), h.Linkname))) {
				return nil, nativeError("unsafe_archive_symlink", false)
			}
			if !selected {
				continue
			}
			dest := strings.TrimPrefix(t.Destination, "/")
			if strings.HasSuffix(t.Member, "/") {
				dest = path.Join(dest, strings.TrimPrefix(n, t.Member))
			}
			e := nativeEntry{name: dest, kind: h.Typeflag, size: h.Size, mode: 0444}
			if h.Typeflag == tar.TypeDir {
				e.mode = 0555
			} else if h.Typeflag == tar.TypeSymlink {
				root := strings.TrimPrefix(t.Destination, "/")
				resolved := path.Join(path.Dir(dest), h.Linkname)
				if !strings.HasPrefix(resolved, root+"/") {
					return nil, nativeError("escaping_installed_symlink", false)
				}
				e.link = h.Linkname
				e.mode = 0777
			} else {
				if h.Mode&0111 != 0 {
					e.mode = 0555
				}
				e.file = filepath.Join(dir, fmt.Sprintf("member-%d", count))
				out, err := os.OpenFile(e.file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if err != nil {
					return nil, err
				}
				_, err = io.Copy(out, tr)
				ce := out.Close()
				if err != nil || ce != nil {
					return nil, nativeError("invalid_archive_content", false)
				}
			}
			if err := add(e); err != nil {
				return nil, err
			}
		}
		// Drain to validate gzip CRC/trailer and bound trailing decompressed content.
		if _, err := io.Copy(io.Discard, lr); err != nil || lr.N <= 0 {
			return nil, nativeError("invalid_archive_trailer", false)
		}
		if len(entries) == 0 {
			return nil, nativeError("archive_layout_missing", false)
		}
	}
	if t.Format == "tar.gz" && !strings.HasSuffix(t.Member, "/") {
		entry, ok := entries[strings.TrimPrefix(t.Destination, "/")]
		if !ok || entry.kind != tar.TypeReg || entry.mode != 0555 {
			return nil, nativeError("archive_executable_layout_missing", false)
		}
	}
	// Parents are canonical layer directories. Reject file/link ancestors rather
	// than allowing extraction order or a symlink to select an installation path.
	for n := range entries {
		for parent := path.Dir(n); strings.HasPrefix(parent, "opt/providers/"); parent = path.Dir(parent) {
			if e, ok := entries[parent]; ok {
				if e.kind != tar.TypeDir {
					return nil, nativeError("archive_parent_conflict", false)
				}
			} else {
				entries[parent] = nativeEntry{name: parent, kind: tar.TypeDir, mode: 0555}
			}
		}
	}
	if strings.HasSuffix(t.Member, "x86_64-unknown-linux-musl/") {
		bin := strings.TrimPrefix(t.Destination, "/") + "/bin/codex"
		e, ok := entries[bin]
		if !ok || e.kind != tar.TypeReg || e.mode != 0555 {
			return nil, nativeError("codex_layout_missing", false)
		}
		n := path.Dir(strings.TrimPrefix(t.Destination, "/")) + "/codex"
		if err := add(nativeEntry{name: n, link: "vendor/bin/codex", kind: tar.TypeSymlink, mode: 0777}); err != nil {
			return nil, err
		}
	}
	// A lexical containment check alone misses links such as x/../../../evil
	// when x itself redirects traversal. Preserve direct relative aliases, but
	// refuse archive links that traverse another link (including cycles), before
	// the kernel can resolve a different physical path during extraction/use.
	for _, entry := range entries {
		if entry.kind != tar.TypeSymlink {
			continue
		}
		current := path.Dir(entry.name)
		for _, component := range strings.Split(entry.link, "/") {
			current = path.Join(current, component)
			if target, ok := entries[current]; ok && target.kind == tar.TypeSymlink {
				return nil, nativeError("archive_symlink_chain", false)
			}
		}
	}
	return entries, nil
}

// AssembleNative appends exactly one canonical layer, preserving the base's
// compressed layers/config except the recipe ENV and required rootfs/history.
// The caller keeps cleanup alive through digest computation and transport.
func AssembleNative(ctx context.Context, base v1.Image, r NativeRecipe, provider string, progress func(string) error) (v1.Image, func(), error) {
	client := nativeHTTPClient()
	defer client.CloseIdleConnections()
	return assembleNative(ctx, base, r, provider, progress, client)
}
func assembleNative(ctx context.Context, base v1.Image, r NativeRecipe, provider string, progress func(string) error, client *http.Client) (v1.Image, func(), error) {
	noop := func() {}
	if err := r.Validate(); err != nil {
		return nil, noop, err
	}
	t, ok := r.Providers[provider]
	if !ok {
		return nil, noop, nativeError("unknown_provider", false)
	}
	cfg, err := base.ConfigFile()
	if err != nil {
		return nil, noop, err
	}
	if cfg.OS != "linux" || cfg.Architecture != "amd64" {
		return nil, noop, nativeError("base_platform", false)
	}
	dir, err := os.MkdirTemp("", "mar-native-")
	if err != nil {
		return nil, noop, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	good := false
	defer func() {
		if !good {
			cleanup()
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	archive := filepath.Join(dir, "download")
	if err = nativeDownload(ctx, client, t, archive, progress); err != nil {
		return nil, noop, err
	}
	entries, err := nativeEntries(t, archive, dir)
	if err != nil {
		return nil, noop, err
	}
	layerPath := filepath.Join(dir, "native.tar.gz")
	out, err := os.OpenFile(layerPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, noop, err
	}
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	names := make([]string, 0, len(entries))
	for n := range entries {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err = ctx.Err(); err != nil {
			break
		}
		e := entries[n]
		h := &tar.Header{Name: n, Linkname: e.link, Mode: e.mode, Size: e.size, Typeflag: e.kind, ModTime: time.Unix(0, 0), Format: tar.FormatUSTAR}
		if err = tw.WriteHeader(h); err != nil {
			break
		}
		if e.kind == tar.TypeReg {
			var f *os.File
			f, err = os.Open(e.file)
			if err != nil {
				break
			}
			_, err = io.Copy(tw, f)
			f.Close()
			if err != nil {
				break
			}
		}
	}
	for _, close := range []func() error{tw.Close, gz.Close, out.Close} {
		if ce := close(); err == nil {
			err = ce
		}
	}
	if err != nil {
		return nil, noop, err
	}
	layer, err := tarball.LayerFromFile(layerPath, tarball.WithMediaType(types.DockerLayer))
	if err != nil {
		return nil, noop, err
	}
	image, err := mutate.Append(base, mutate.Addendum{Layer: layer, History: v1.History{CreatedBy: "MAR native acquisition " + r.ID()}})
	if err != nil {
		return nil, noop, err
	}
	cfg, err = image.ConfigFile()
	if err != nil {
		return nil, noop, err
	}
	runtimeEnv := map[string]string{"MAR_NATIVE_VERSION": provider + "-" + t.Version}
	for k, v := range t.Env {
		if k != "MAR_NATIVE_VERSION" {
			runtimeEnv[k] = v
		}
	}
	keys := make([]string, 0, len(runtimeEnv))
	for k := range runtimeEnv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	filtered := []string{}
	for _, env := range cfg.Config.Env {
		k, _, _ := strings.Cut(env, "=")
		if _, ok := runtimeEnv[k]; !ok {
			filtered = append(filtered, env)
		}
	}
	for _, k := range keys {
		filtered = append(filtered, k+"="+runtimeEnv[k])
	}
	cfg.Config.Env = filtered
	image, err = mutate.ConfigFile(image, cfg)
	if err != nil {
		return nil, noop, err
	}
	good = true
	return image, cleanup, nil
}
