package blob

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// PrefixLister lists the keys a bucket holds under a prefix, read-only: for
// a census that must see the objects no document points at (the
// exact-births census, pkg/migrate/steps/exactbirths). Optional, like
// IRBlobLister: the S3 client implements it, Client does not carry it.
type PrefixLister interface {
	// Bucket names the bucket the listing reads, for a report and a
	// fingerprint: where it is and its name, never a credential.
	Bucket() string
	// ListPrefix returns the first keys under prefix, in the order the
	// bucket lists them, at most limit, and whether more keys follow them.
	// limit is positive. It reads no object and writes nothing.
	ListPrefix(ctx context.Context, prefix string, limit int) (keys []string, more bool, err error)
}

var _ PrefixLister = (*S3Client)(nil)

// ExactRoots are the key roots of the bucket that only a run of the exact
// format or of the incarnation protocol writes, in a fixed order:
// run-data-v1/, which holds every protocol-1 run's data
// (store.IncarnationDataScope.BlobPrefix), then the format-2 roots of the
// artifacts (artifactKeyForFormat) and of the run objects
// (runObjectKeyForFormat). The historical roots (artifacts/, attachments/,
// tools/, sessions/, runfiles/, ir/, uploads/) hold format 1's keys and are
// none of them; a format 2 × protocol 0 run's IR shares ir/ with format 1.
// The exact-births census lists each root.
func ExactRoots() []string {
	return []string{"run-data-v1/", "artifacts-v2/", "attachments-v2/", "tools-v2/", "sessions-v2/", "runfiles-v2/"}
}

// maxListKeys is the most keys one ListObjectsV2 page carries.
const maxListKeys = 1000

// Bucket implements PrefixLister: the endpoint's scheme, host and path and
// the bucket's name, or s3://<bucket> on AWS S3 (no endpoint).
func (c *S3Client) Bucket() string { return c.location }

// bucketLocation names a bucket by where it is, for Bucket: the user info,
// query and fragment of the endpoint are left out, so a credential written
// into it is never repeated.
func bucketLocation(endpoint, bucket string) string {
	if endpoint == "" {
		return "s3://" + bucket
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return bucket + " at an endpoint that is not an absolute URL"
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: strings.TrimSuffix(u.Path, "/")}).String() + "/" + bucket
}

// ListPrefix implements PrefixLister over ListObjectsV2, reading until it
// holds one key past limit, which says more follow, or the listing ends,
// with the guarded pagination of the other listings: a page that fails to
// list, a key outside prefix (ErrListingOutsidePrefix), an object listed
// without a key and a truncated page that cannot advance (listingStuck) each
// fail the listing, since a census never reads a listing it could not trust
// as an empty one. Every key of a page it reads is checked, kept or not.
// limit+1 is computed only below maxListKeys, so every positive limit,
// math.MaxInt included, lists without overflow.
func (c *S3Client) ListPrefix(ctx context.Context, prefix string, limit int) ([]string, bool, error) {
	if limit <= 0 {
		return nil, false, fmt.Errorf("blob: list %s: limit %d, want a positive one", prefix, limit)
	}
	in := &s3.ListObjectsV2Input{
		Bucket: aws.String(c.bucket),
		Prefix: aws.String(prefix),
	}
	if limit < maxListKeys {
		in.MaxKeys = aws.Int32(int32(limit + 1))
	}
	pager := s3.NewListObjectsV2Paginator(c.client, in)
	keys := make([]string, 0, min(limit, maxListKeys-1)+1)
	prevToken := ""
	for len(keys) <= limit && pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, false, fmt.Errorf("blob: list %s: %w", prefix, err)
		}
		if err := listingStuck(prefix, page, prevToken); err != nil {
			return nil, false, err
		}
		prevToken = aws.ToString(page.NextContinuationToken)
		for _, obj := range page.Contents {
			if obj.Key == nil {
				return nil, false, fmt.Errorf("blob: list %s: the S3 gateway listed an object without a key", prefix)
			}
			if !strings.HasPrefix(*obj.Key, prefix) {
				return nil, false, fmt.Errorf("%w: listing %s returned a key outside it", ErrListingOutsidePrefix, prefix)
			}
			if len(keys) <= limit {
				keys = append(keys, *obj.Key)
			}
		}
	}
	if len(keys) > limit {
		return keys[:limit], true, nil
	}
	return keys, false, nil
}
