package backup

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // B2 requires SHA-1 checksums on uploads
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

// b2API is Backblaze B2's native API endpoint (tests point it elsewhere).
const b2API = "https://api.backblazeb2.com"

// b2MaxUpload is the largest file one B2 upload call accepts.
const b2MaxUpload = 5_000_000_000

// B2Error is an error answer from the B2 API.
type B2Error struct {
	Status  int    `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *B2Error) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("Backblaze: %s (HTTP %d)", e.Code, e.Status)
	}
	return "Backblaze: " + e.Message
}

// ErrB2Auth is returned when B2 refuses the key ID or application key.
var ErrB2Auth = errors.New("Backblaze refused the key ID or application key")

// b2Session is an authorized B2 connection (tokens last 24 hours; every
// offsite operation starts a new one).
type b2Session struct {
	hc                  *http.Client
	accountID, token    string
	apiURL, downloadURL string
	allowedBucketID     string
	allowedBucket       string
	capabilities        []string
}

func b2Authorize(ctx context.Context, hc *http.Client, base, keyID, appKey string) (*b2Session, error) {
	if base == "" {
		base = b2API
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/b2api/v2/b2_authorize_account", nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(keyID, appKey)
	var out struct {
		AccountID          string `json:"accountId"`
		AuthorizationToken string `json:"authorizationToken"`
		APIURL             string `json:"apiUrl"`
		DownloadURL        string `json:"downloadUrl"`
		Allowed            struct {
			BucketID     *string  `json:"bucketId"`
			BucketName   *string  `json:"bucketName"`
			Capabilities []string `json:"capabilities"`
		} `json:"allowed"`
	}
	if err := b2Do(hc, req, &out); err != nil {
		var be *B2Error
		if errors.As(err, &be) && (be.Status == http.StatusUnauthorized || be.Status == http.StatusForbidden) {
			return nil, ErrB2Auth
		}
		return nil, err
	}
	s := &b2Session{hc: hc, accountID: out.AccountID, token: out.AuthorizationToken, apiURL: out.APIURL,
		downloadURL: out.DownloadURL, capabilities: out.Allowed.Capabilities}
	if out.Allowed.BucketID != nil {
		s.allowedBucketID = *out.Allowed.BucketID
	}
	if out.Allowed.BucketName != nil {
		s.allowedBucket = *out.Allowed.BucketName
	}
	return s, nil
}

// can reports whether the key has a capability ("writeFiles", ...).
func (s *b2Session) can(c string) bool { return slices.Contains(s.capabilities, c) }

// bucketID finds a bucket's id by name.
func (s *b2Session) bucketID(ctx context.Context, name string) (string, error) {
	if s.allowedBucket != "" {
		if s.allowedBucket != name {
			return "", fmt.Errorf("this key only works with the bucket %q", s.allowedBucket)
		}
		if s.allowedBucketID != "" {
			return s.allowedBucketID, nil
		}
	}
	var out struct {
		Buckets []struct {
			BucketID   string `json:"bucketId"`
			BucketName string `json:"bucketName"`
		} `json:"buckets"`
	}
	if err := s.call(ctx, "b2_list_buckets", map[string]string{"accountId": s.accountID, "bucketName": name}, &out); err != nil {
		return "", err
	}
	for _, b := range out.Buckets {
		if b.BucketName == name {
			return b.BucketID, nil
		}
	}
	return "", fmt.Errorf("no bucket named %q in this Backblaze account", name)
}

// b2File is a file in a bucket.
type b2File struct {
	FileID          string `json:"fileId"`
	FileName        string `json:"fileName"`
	ContentLength   int64  `json:"contentLength"`
	UploadTimestamp int64  `json:"uploadTimestamp"` // ms since the epoch
	Action          string `json:"action"`          // "upload" for a live file
}

// list returns the files whose names start with prefix.
func (s *b2Session) list(ctx context.Context, bucketID, prefix string) ([]b2File, error) {
	var files []b2File
	start := ""
	for {
		in := map[string]any{"bucketId": bucketID, "prefix": prefix, "maxFileCount": 1000}
		if start != "" {
			in["startFileName"] = start
		}
		var out struct {
			Files        []b2File `json:"files"`
			NextFileName *string  `json:"nextFileName"`
		}
		if err := s.call(ctx, "b2_list_file_names", in, &out); err != nil {
			return nil, err
		}
		for _, f := range out.Files {
			if f.Action == "upload" {
				files = append(files, f)
			}
		}
		if out.NextFileName == nil || *out.NextFileName == "" {
			return files, nil
		}
		start = *out.NextFileName
	}
}

// remove deletes one file version.
func (s *b2Session) remove(ctx context.Context, f b2File) error {
	return s.call(ctx, "b2_delete_file_version", map[string]string{"fileName": f.FileName, "fileId": f.FileID}, nil)
}

// upload sends a local file to the bucket as name. Upload URLs can be
// busy or expire: those failures get a fresh URL and another try.
func (s *b2Session) upload(ctx context.Context, bucketID, name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha1.New() //nolint:gosec // required by B2
	size, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	if size > b2MaxUpload {
		return fmt.Errorf("%s is %d bytes, more than one Backblaze upload takes (5 GB)", name, size)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	var last error
	for attempt := range 4 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			}
		}
		var u struct {
			UploadURL          string `json:"uploadUrl"`
			AuthorizationToken string `json:"authorizationToken"`
		}
		if err := s.call(ctx, "b2_get_upload_url", map[string]string{"bucketId": bucketID}, &u); err != nil {
			if retryable(err) {
				last = err
				continue
			}
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.UploadURL, io.NewSectionReader(f, 0, size))
		if err != nil {
			return err
		}
		req.ContentLength = size
		req.Header.Set("Authorization", u.AuthorizationToken)
		req.Header.Set("X-Bz-File-Name", name) // names are limited to URL-safe characters
		req.Header.Set("Content-Type", "application/gzip")
		req.Header.Set("X-Bz-Content-Sha1", sum)
		if err := b2Do(s.hc, req, nil); err != nil {
			if retryable(err) {
				last = err
				continue
			}
			return err
		}
		return nil
	}
	return last
}

// download writes a file of the bucket to w.
func (s *b2Session) download(ctx context.Context, bucket, name string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.downloadURL+"/file/"+bucket+"/"+name, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", s.token)
	resp, err := s.hc.Do(req)
	if err != nil {
		return fmt.Errorf("Backblaze: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return b2Err(resp)
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

// call posts JSON to an API operation.
func (s *b2Session) call(ctx context.Context, op string, in, out any) error {
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.apiURL+"/b2api/v2/"+op, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", s.token)
	req.Header.Set("Content-Type", "application/json")
	return b2Do(s.hc, req, out)
}

func b2Do(hc *http.Client, req *http.Request, out any) error {
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("Backblaze: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return b2Err(resp)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("Backblaze: bad answer: %w", err)
	}
	return nil
}

func b2Err(resp *http.Response) error {
	e := &B2Error{}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(raw, e) != nil || e.Code == "" {
		e.Code = strings.ToLower(http.StatusText(resp.StatusCode))
	}
	e.Status = resp.StatusCode
	return e
}

// retryable reports whether an upload failure deserves a new upload URL.
func retryable(err error) bool {
	var be *B2Error
	if errors.As(err, &be) {
		return be.Status == http.StatusUnauthorized || be.Status == http.StatusRequestTimeout ||
			be.Status == http.StatusTooManyRequests || be.Status >= 500
	}
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}
