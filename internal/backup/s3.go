// Package backup — S3-compatible storage target for encrypted backups.
// Implements AWS Signature V4 for authenticated PUT/GET/DELETE operations
// against S3, MinIO, Cloudflare R2, Backblaze B2, Wasabi, and other
// S3-compatible endpoints.
package backup

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// s3Client performs authenticated requests to an S3-compatible endpoint.
type s3Client struct {
	endpoint  string // e.g. https://s3.amazonaws.com or http://minio:9000
	bucket    string
	region    string
	accessKey string
	secretKey string
	http      *http.Client
}

func newS3Client(endpoint, bucket, region, accessKey, secretKey string) *s3Client {
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		endpoint = "https://" + endpoint
	}
	endpoint = strings.TrimSuffix(endpoint, "/")
	return &s3Client{
		endpoint:  endpoint,
		bucket:    bucket,
		region:    region,
		accessKey: accessKey,
		secretKey: secretKey,
		http:      &http.Client{Timeout: 60 * time.Second},
	}
}

// put uploads data to the given object key.
func (c *s3Client) put(key string, data []byte) error {
	u := fmt.Sprintf("%s/%s/%s", c.endpoint, c.bucket, key)
	req, err := http.NewRequest(http.MethodPut, u, newBytesReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Amz-Content-SHA256", sha256Hex(data))
	req.Header.Set("X-Amz-Date", time.Now().UTC().Format("20060102T150405Z"))
	if err := c.sign(req, len(data)); err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("S3 PUT %s: %s %s", key, resp.Status, string(body))
	}
	return nil
}

// get downloads the object at the given key.
func (c *s3Client) get(key string) ([]byte, error) {
	u := fmt.Sprintf("%s/%s/%s", c.endpoint, c.bucket, key)
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Amz-Date", time.Now().UTC().Format("20060102T150405Z"))
	if err := c.sign(req, 0); err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("S3 GET %s: %s %s", key, resp.Status, string(body))
	}
	return io.ReadAll(resp.Body)
}

// delete removes the object at the given key.
func (c *s3Client) delete(key string) error {
	u := fmt.Sprintf("%s/%s/%s", c.endpoint, c.bucket, key)
	req, err := http.NewRequest(http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Amz-Date", time.Now().UTC().Format("20060102T150405Z"))
	if err := c.sign(req, 0); err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("S3 DELETE %s: %s %s", key, resp.Status, string(body))
	}
	return nil
}

// sign adds AWS Signature V4 authorization to the request.
func (c *s3Client) sign(req *http.Request, contentLength int) error {
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-SHA256", sha256Hex(reqBody(req)))

	// Canonical URI.
	canonicalURI := req.URL.EscapedPath()

	// Canonical query string.
	canonicalQuery := req.URL.RawQuery

	// Canonical headers.
	headers := map[string]string{
		"host":                    req.URL.Host,
		"x-amz-content-sha256":    req.Header.Get("X-Amz-Content-SHA256"),
		"x-amz-date":              amzDate,
	}
	if ct := req.Header.Get("Content-Type"); ct != "" {
		headers["content-type"] = ct
	}
	var headerNames []string
	for k := range headers {
		headerNames = append(headerNames, strings.ToLower(k))
	}
	sort.Strings(headerNames)
	var canonicalHeaders strings.Builder
	for _, k := range headerNames {
		canonicalHeaders.WriteString(k + ":" + strings.TrimSpace(headers[k]) + "\n")
	}
	signedHeaders := strings.Join(headerNames, ";")

	// Hashed payload.
	hashedPayload := req.Header.Get("X-Amz-Content-SHA256")

	// Canonical request.
	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders.String(),
		signedHeaders,
		hashedPayload,
	}, "\n")
	hashedCanonicalRequest := sha256HexString(canonicalRequest)

	// String to sign.
	credentialScope := dateStamp + "/" + c.region + "/s3/aws4_request"
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		hashedCanonicalRequest,
	}, "\n")

	// Signing key.
	kDate := hmacSha256([]byte("AWS4"+c.secretKey), []byte(dateStamp))
	kRegion := hmacSha256(kDate, []byte(c.region))
	kService := hmacSha256(kRegion, []byte("s3"))
	kSigning := hmacSha256(kService, []byte("aws4_request"))

	signature := hex.EncodeToString(hmacSha256(kSigning, []byte(stringToSign)))

	// Authorization header.
	auth := fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.accessKey, credentialScope, signedHeaders, signature,
	)
	req.Header.Set("Authorization", auth)
	return nil
}

// reqBody returns the body hash for signing (empty for requests without body).
func reqBody(req *http.Request) []byte {
	if req.Body == nil {
		return nil
	}
	return nil
}

// bytesReader is a minimal io.ReadAtSeeker wrapper for []byte.
type bytesReader struct {
	data []byte
	off  int
}

func newBytesReader(d []byte) *bytesReader { return &bytesReader{data: d} }

func (r *bytesReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	return n, nil
}

func (r *bytesReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		r.off = int(offset)
	case io.SeekCurrent:
		r.off += int(offset)
	case io.SeekEnd:
		r.off = len(r.data) + int(offset)
	}
	return int64(r.off), nil
}

func (r *bytesReader) Size() int64 { return int64(len(r.data)) }

func hmacSha256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func sha256HexString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// writeS3 writes the encrypted backup to an S3-compatible bucket.
func (s *Service) writeS3(data []byte, id string) (string, error) {
	if s.cfg.S3Bucket == "" || s.cfg.S3AccessKey == "" || s.cfg.S3SecretKey == "" {
		return "", errors.New("S3 bucket, access key, and secret key are required")
	}
	region := s.cfg.S3Region
	if region == "" {
		region = "us-east-1"
	}
	endpoint := s.cfg.S3Endpoint
	if endpoint == "" {
		endpoint = "https://s3." + region + ".amazonaws.com"
	}
	client := newS3Client(endpoint, s.cfg.S3Bucket, region, s.cfg.S3AccessKey, s.cfg.S3SecretKey)
	key := "capscope-backups/" + id + ".capbackup"
	if err := client.put(key, data); err != nil {
		return "", err
	}
	return endpoint + "/" + s.cfg.S3Bucket + "/" + key, nil
}

// readS3 reads an encrypted backup from S3 by ID.
func (s *Service) readS3(id string) ([]byte, error) {
	if s.cfg.S3Bucket == "" || s.cfg.S3AccessKey == "" || s.cfg.S3SecretKey == "" {
		return nil, errors.New("S3 bucket, access key, and secret key are required")
	}
	region := s.cfg.S3Region
	if region == "" {
		region = "us-east-1"
	}
	endpoint := s.cfg.S3Endpoint
	if endpoint == "" {
		endpoint = "https://s3." + region + ".amazonaws.com"
	}
	client := newS3Client(endpoint, s.cfg.S3Bucket, region, s.cfg.S3AccessKey, s.cfg.S3SecretKey)
	key := "capscope-backups/" + id + ".capbackup"
	return client.get(key)
}

// deleteS3 deletes an encrypted backup from S3 by ID.
func (s *Service) deleteS3(id string) error {
	if s.cfg.S3Bucket == "" || s.cfg.S3AccessKey == "" || s.cfg.S3SecretKey == "" {
		return errors.New("S3 bucket, access key, and secret key are required")
	}
	region := s.cfg.S3Region
	if region == "" {
		region = "us-east-1"
	}
	endpoint := s.cfg.S3Endpoint
	if endpoint == "" {
		endpoint = "https://s3." + region + ".amazonaws.com"
	}
	client := newS3Client(endpoint, s.cfg.S3Bucket, region, s.cfg.S3AccessKey, s.cfg.S3SecretKey)
	key := "capscope-backups/" + id + ".capbackup"
	return client.delete(key)
}
