package s3backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/bds421/rho-kit/infra/v2/storage"
)

var _ storage.RangeReader = (*Backend)(nil)

// errRangeIgnored is an answer without the asked range, from an endpoint
// that ignored the Range header.
var errRangeIgnored = errors.New("s3backend: get range: the endpoint did not answer with the range")

// GetRange implements [storage.RangeReader] with a GetObject of an HTTP
// Range, and of If-Match for r.IfMatch (412 is [storage.ErrObjectChanged]).
// The meta's Size is the object's, from the answer's Content-Range, and its
// ETag the object's; an endpoint that ignores the range fails rather than
// returning the whole object.
func (b *Backend) GetRange(ctx context.Context, key string, r storage.Range) (io.ReadCloser, storage.ObjectMeta, error) {
	ctx, span := otel.Tracer(tracerName).Start(ctx, "s3.GetRange")
	defer span.End()
	span.SetAttributes(
		attribute.String("storage.bucket", b.bucket),
		attribute.Int("storage.key_len", len(key)),
	)
	if err := storage.ValidateKey(key); err != nil {
		return nil, storage.ObjectMeta{}, err
	}
	if err := storage.ValidateRange(r); err != nil {
		return nil, storage.ObjectMeta{}, err
	}

	start := now()
	out, err := b.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket:  aws.String(b.bucket),
		Key:     aws.String(key),
		Range:   aws.String(fmt.Sprintf("bytes=%d-%d", r.Offset, r.Offset+r.Length-1)),
		IfMatch: optional(r.IfMatch),
	})
	b.metrics.observeOp(b.instance, "get_range", start, s3MetricErr(err))
	switch {
	case err == nil:
	case isS3NotFound(err):
		return nil, storage.ObjectMeta{}, fmt.Errorf("s3backend: get range: %w", storage.ErrObjectNotFound)
	case isAPIError(err, "InvalidRange"):
		return nil, storage.ObjectMeta{}, storage.ErrInvalidRange
	case isAPIError(err, "PreconditionFailed"):
		return nil, storage.ObjectMeta{}, storage.ErrObjectChanged
	default:
		opErr := storage.WrapSafe("s3backend: get range failed", err)
		span.SetStatus(codes.Error, storage.SpanErrorDescription(opErr))
		return nil, storage.ObjectMeta{}, opErr
	}

	// An empty object has no range to answer with: some endpoints send 200
	// with no body and no Content-Range instead of 416.
	if out.ContentRange == nil && aws.ToInt64(out.ContentLength) == 0 && out.ContentLength != nil {
		_ = out.Body.Close()
		return nil, storage.ObjectMeta{}, storage.ErrInvalidRange
	}
	first, total, ok := parseContentRange(aws.ToString(out.ContentRange))
	if !ok || first != r.Offset {
		_ = out.Body.Close()
		return nil, storage.ObjectMeta{}, errRangeIgnored
	}
	meta := storage.ObjectMeta{
		Size:        total,
		ContentType: aws.ToString(out.ContentType),
		ETag:        aws.ToString(out.ETag),
		Custom:      storage.CloneCustomMeta(out.Metadata),
	}
	if out.LastModified != nil {
		meta.LastModified = *out.LastModified
	}
	return storage.LimitRange(out.Body, r.Length), meta, nil
}

// isAPIError reports an S3 error of code: InvalidRange (416) for a range
// past the end, PreconditionFailed (412) for an If-Match of another
// version.
func isAPIError(err error, code string) bool {
	apiErr, ok := errors.AsType[smithy.APIError](err)
	return ok && apiErr.ErrorCode() == code
}

// optional is nil for an empty string.
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return aws.String(s)
}

// parseContentRange reads "bytes first-last/total" (RFC 9110 14.4); an
// unknown total ("*") is not accepted.
func parseContentRange(v string) (first, total int64, ok bool) {
	spec, found := strings.CutPrefix(v, "bytes ")
	if !found {
		return 0, 0, false
	}
	span, size, found := strings.Cut(spec, "/")
	if !found {
		return 0, 0, false
	}
	from, to, found := strings.Cut(span, "-")
	if !found {
		return 0, 0, false
	}
	first, err1 := strconv.ParseInt(from, 10, 64)
	last, err2 := strconv.ParseInt(to, 10, 64)
	total, err3 := strconv.ParseInt(size, 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || first < 0 || last < first || total <= last {
		return 0, 0, false
	}
	return first, total, true
}
