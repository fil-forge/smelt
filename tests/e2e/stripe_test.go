//go:build e2e

package e2e

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fil-forge/smelt/pkg/stack"
)

// TestIngotStoresAnObjectAsAStripe boots the RS 2+1 topology of
// manifests/piri-3-failure-domains.yml, puts an object large enough to be
// coded, and checks that ingot recorded it as stripes of three pieces on three
// different nodes. Ingot does not read a stripe back yet.
func TestIngotStoresAnObjectAsAStripe(t *testing.T) {
	ctx := t.Context()
	opts := []stack.Option{
		stack.WithPiriNodes(
			stack.PiriNodeConfig{Postgres: true},
			stack.PiriNodeConfig{Postgres: true},
			stack.PiriNodeConfig{Postgres: true},
		),
		stack.WithFailureDomains(),
		stack.WithIngotStripe(2, 1),
		stack.WithTimeout(10 * time.Minute),
	}
	if os.Getenv("SMELT_WORKSPACE") != "" {
		opts = append(opts, stack.WithWorkspaceBinaries())
	}
	s := stack.NewTestStack(t, opts...)
	waitHTTPOK(t, s.IngotEndpoint()+"/health", 2*time.Minute)

	// shortcut: an ingot image without fil-forge/ingot#502 ignores the
	// scheme and stores blobs; skip until ingot:main carries it.
	if out := psql(t, s, "SELECT to_regclass('ingot.stripe_pieces') IS NOT NULL"); out != "t" {
		t.Skip("this ingot image does not store stripes")
	}

	region, _, err := s.Exec(ctx, "ingot", "printenv", "INGOT_REGION")
	if err != nil {
		t.Fatalf("read ingot region: %v", err)
	}
	c := newS3Client(t, s, strings.TrimSpace(region))

	const bucket, key = "any-bucket", "any-object"
	if r := c.do(t, http.MethodPut, "/"+bucket, nil); r.status != http.StatusOK {
		t.Fatalf("create bucket: HTTP %d %s", r.status, r.body)
	}
	// A body of 5 MiB or more is coded; a smaller one is stored as copies.
	data := make([]byte, 6<<20)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	if r := c.do(t, http.MethodPut, "/"+bucket+"/"+key, data); r.status != http.StatusOK {
		t.Fatalf("put object: HTTP %d %s", r.status, r.body)
	}

	// One line per stripe: its slots and how many nodes hold them.
	rows := psql(t, s, "SELECT count(*), count(DISTINCT provider) FROM ingot.stripe_pieces WHERE provider <> '' GROUP BY stripe")
	if rows == "" {
		t.Fatal("ingot recorded no stripe for the object")
	}
	for _, row := range strings.Split(rows, "\n") {
		if row != "3|3" {
			t.Errorf("a stripe has %s (slots|nodes), want 3 slots on 3 nodes", row)
		}
	}
}

// psql runs query against ingot's registry and returns its unaligned,
// tuples-only output.
func psql(t *testing.T, s *stack.Stack, query string) string {
	t.Helper()
	out, stderr, err := s.Exec(t.Context(), "ingot-postgres", "psql", "-U", "ingot", "-d", "ingot", "-At", "-c", query)
	if err != nil {
		t.Fatalf("psql %q: %v %s", query, err, stderr)
	}
	return strings.TrimSpace(out)
}

// s3Client signs path-style S3 requests with SigV4. smelt's go.mod has no
// S3 SDK and the test needs only PUT.
type s3Client struct {
	endpoint, region, id, secret string
}

type s3Response struct {
	status int
	body   []byte
}

// newS3Client creates a tenant on hilt with a key that may create a bucket
// and put objects.
func newS3Client(t *testing.T, s *stack.Stack, region string) *s3Client {
	t.Helper()
	const tenant = "any-tenant"
	hilt := func(method, path string, body any) []byte {
		var rd io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, s.HiltEndpoint()+path, rd)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+s.HiltPartnerKey())
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode/100 != 2 {
			// The response of a key creation holds its secret: leave it out.
			t.Fatalf("%s %s: HTTP %d", method, path, resp.StatusCode)
		}
		return out
	}
	hilt(http.MethodPut, "/tenants/"+tenant, nil)
	var key struct {
		AccessKeyID     string `json:"accessKeyId"`
		SecretAccessKey string `json:"secretAccessKey"`
	}
	body := hilt(http.MethodPost, "/tenants/"+tenant+"/access-keys", map[string]any{
		"name":        "any-key",
		"permissions": []string{"s3:CreateBucket", "s3:PutObject"},
	})
	if err := json.Unmarshal(body, &key); err != nil || key.AccessKeyID == "" || key.SecretAccessKey == "" {
		t.Fatalf("access key response incomplete (err=%v)", err)
	}
	return &s3Client{endpoint: s.IngotEndpoint(), region: region, id: key.AccessKeyID, secret: key.SecretAccessKey}
}

func (c *s3Client) do(t *testing.T, method, path string, body []byte) s3Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, c.endpoint+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	amzDate, day := now.Format("20060102T150405Z"), now.Format("20060102")
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)

	const signedHeaders = "host;x-amz-content-sha256;x-amz-date"
	canonical := strings.Join([]string{
		method, req.URL.EscapedPath(), req.URL.RawQuery,
		"host:" + req.URL.Host + "\nx-amz-content-sha256:" + payloadHash + "\nx-amz-date:" + amzDate + "\n",
		signedHeaders, payloadHash,
	}, "\n")
	scope := day + "/" + c.region + "/s3/aws4_request"
	canonicalHash := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(canonicalHash[:])
	signingKey := hmacSHA256(hmacSHA256(hmacSHA256(hmacSHA256([]byte("AWS4"+c.secret), day), c.region), "s3"), "aws4_request")
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.id, scope, signedHeaders, hex.EncodeToString(hmacSHA256(signingKey, toSign))))

	resp, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	return s3Response{status: resp.StatusCode, body: out}
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}
