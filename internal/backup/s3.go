package backup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/uptimy/agent/internal/version"
)

// S3 uploads snapshots to an S3-compatible bucket (AWS, Cloudflare R2,
// Backblaze B2, DigitalOcean Spaces, MinIO, ...): one signed PUT per file,
// path-style (endpoint/bucket/key), which every one of them accepts. Hand
// written rather than an SDK to keep the agent small.
type S3 struct {
	Endpoint  string // https://s3.eu-central-1.amazonaws.com
	Region    string // us-east-1 if empty; R2 takes "auto"
	Bucket    string
	Prefix    string // put in front of each file name, e.g. "agents/prod/"
	AccessKey string
	SecretKey string
	Client    *http.Client
}

// Key is where a snapshot file goes in the bucket.
func (s *S3) Key(file string) string { return s.Prefix + file }

// Upload puts a local file into the bucket under key.
func (s *S3) Upload(ctx context.Context, key, path string) error {
	f, err := os.Open(path) //nolint:gosec // G304: a snapshot the agent just wrote
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.objectURL(key), io.NopCloser(f))
	if err != nil {
		return err
	}
	req.ContentLength = fi.Size()
	req.Header.Set("Content-Type", "application/vnd.sqlite3")
	return s.do(req, hex.EncodeToString(h.Sum(nil)))
}

// CreateBucket creates the bucket; for tests against a fresh server.
func (s *S3) CreateBucket(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, strings.TrimRight(s.Endpoint, "/")+"/"+s.Bucket, nil)
	if err != nil {
		return err
	}
	return s.do(req, emptySHA256)
}

// Download writes an object to path, replacing any file there.
func (s *S3) Download(ctx context.Context, key, path string) error {
	resp, err := s.get(ctx, s.objectURL(key))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // G304: a path the restore command chose
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return fmt.Errorf("download %s: %w", key, err)
	}
	return f.Close()
}

// Latest returns the key of the newest snapshot under Prefix, or "" when
// there is none. Snapshot names sort by the time they were taken.
func (s *S3) Latest(ctx context.Context) (string, error) {
	var latest, token string
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {s.Prefix + prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := s.get(ctx, strings.TrimRight(s.Endpoint, "/")+"/"+uriEncode(s.Bucket)+"?"+canonicalQuery(q))
		if err != nil {
			return "", err
		}
		var page struct {
			Contents []struct {
				Key string
			}
			IsTruncated           bool
			NextContinuationToken string
		}
		err = xml.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if err != nil {
			return "", fmt.Errorf("list %s: %w", s.Bucket, err)
		}
		for _, o := range page.Contents {
			name := strings.TrimPrefix(o.Key, s.Prefix)
			if !strings.Contains(name, "/") && strings.HasSuffix(name, suffix) && o.Key > latest {
				latest = o.Key
			}
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return latest, nil
		}
		token = page.NextContinuationToken
	}
}

// get sends a signed GET and returns the response when it's a 200.
func (s *S3) get(ctx context.Context, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	s.sign(req, emptySHA256, time.Now())
	resp, err := s.client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, responseError(resp)
	}
	return resp, nil
}

func (s *S3) objectURL(key string) string {
	segs := strings.Split(key, "/")
	for i, seg := range segs {
		segs[i] = uriEncode(seg)
	}
	return strings.TrimRight(s.Endpoint, "/") + "/" + uriEncode(s.Bucket) + "/" + strings.Join(segs, "/")
}

func (s *S3) do(req *http.Request, payloadHash string) error {
	s.sign(req, payloadHash, time.Now())
	resp, err := s.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return responseError(resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func (s *S3) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	// A redirect (say, to a login page) would turn a PUT into a GET whose
	// 200 looks like success; take it as the error it is.
	return &http.Client{Timeout: 30 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// responseError turns an S3 error response into an error with its code and
// message (<Code>AccessDenied</Code><Message>...</Message>).
func responseError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	code, msg := xmlField(body, "Code"), xmlField(body, "Message")
	switch {
	case code != "" && msg != "":
		return fmt.Errorf("S3 answered %d %s: %s", resp.StatusCode, code, msg)
	case code != "":
		return fmt.Errorf("S3 answered %d %s", resp.StatusCode, code)
	default:
		return fmt.Errorf("S3 answered %s", resp.Status)
	}
}

func xmlField(body []byte, name string) string {
	s := string(body)
	start := strings.Index(s, "<"+name+">")
	end := strings.Index(s, "</"+name+">")
	if start < 0 || end < start {
		return ""
	}
	return s[start+len(name)+2 : end]
}

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// sign adds AWS Signature Version 4 headers to req, signing the host, the
// x-amz-* headers and the payload hash.
// https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
func (s *S3) sign(req *http.Request, payloadHash string, now time.Time) {
	region := s.Region
	if region == "" {
		region = "us-east-1"
	}
	amzDate := now.UTC().Format("20060102T150405Z")
	day := amzDate[:8]
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "uptimy-agent/"+version.Version)
	}

	// Signed: host and every x-amz-* header, plus any listed in toSign.
	headers := map[string]string{"host": req.URL.Host}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") || lk == "range" || lk == "content-type" {
			headers[lk] = strings.TrimSpace(strings.Join(v, ","))
		}
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k + ":" + headers[k] + "\n")
	}
	signed := strings.Join(names, ";")

	canonical := strings.Join([]string{
		req.Method,
		canonicalPath(req.URL),
		canonicalQuery(req.URL.Query()),
		canonHeaders.String(),
		signed,
		payloadHash,
	}, "\n")
	scope := day + "/" + region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hexSHA256(canonical)

	key := hmacSHA256([]byte("AWS4"+s.SecretKey), day)
	key = hmacSHA256(key, region)
	key = hmacSHA256(key, "s3")
	key = hmacSHA256(key, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(key, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.AccessKey+"/"+scope+
		", SignedHeaders="+signed+", Signature="+sig)
}

// canonicalPath is the URL path as sent, already encoded by objectURL; S3
// doesn't encode it a second time.
func canonicalPath(u *url.URL) string {
	if p := u.EscapedPath(); p != "" {
		return p
	}
	return "/"
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := q[k]
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, uriEncode(k)+"="+uriEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

// uriEncode encodes everything but unreserved characters, as SigV4 wants.
func uriEncode(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func hexSHA256(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}
