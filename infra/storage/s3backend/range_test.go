package s3backend

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/infra/v2/storage"
)

func TestGetRangeAsksForTheRangeAndReadsTheTotal(t *testing.T) {
	var asked string
	b := newTestBackend(&mockS3Client{getFn: func(_ context.Context, in *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
		asked = aws.ToString(in.Range) + " " + aws.ToString(in.IfMatch)
		return &s3.GetObjectOutput{
			Body:         io.NopCloser(strings.NewReader("3456")),
			ContentRange: aws.String("bytes 3-6/10"),
			ContentType:  aws.String("application/zip"),
			ETag:         aws.String(`"v1"`),
		}, nil
	}})
	rc, meta, err := b.GetRange(t.Context(), "k", storage.Range{Offset: 3, Length: 4, IfMatch: `"v1"`})
	require.NoError(t, err)
	got, _ := io.ReadAll(rc)
	assert.Equal(t, `bytes=3-6 "v1"`, asked)
	assert.Equal(t, `"v1"`, meta.ETag)
	assert.Equal(t, "3456", string(got))
	assert.Equal(t, int64(10), meta.Size)
	assert.Equal(t, "application/zip", meta.ContentType)
}

func TestGetRangeFailures(t *testing.T) {
	answer := func(out *s3.GetObjectOutput, err error) *Backend {
		return newTestBackend(&mockS3Client{getFn: func(context.Context, *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
			return out, err
		}})
	}
	whole := func(contentRange *string) *s3.GetObjectOutput {
		return &s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader("0123456789")), ContentRange: contentRange}
	}
	cases := map[string]struct {
		b    *Backend
		want error
	}{
		"past the end":    {answer(nil, &smithy.GenericAPIError{Code: "InvalidRange"}), storage.ErrInvalidRange},
		"another version": {answer(nil, &smithy.GenericAPIError{Code: "PreconditionFailed"}), storage.ErrObjectChanged},
		"missing":         {answer(nil, &smithy.GenericAPIError{Code: "NoSuchKey"}), storage.ErrObjectNotFound},
		"empty object":    {answer(&s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader("")), ContentLength: aws.Int64(0)}, nil), storage.ErrInvalidRange},
		"range ignored":   {answer(whole(nil), nil), errRangeIgnored},
		"other range":     {answer(whole(aws.String("bytes 0-9/10")), nil), errRangeIgnored},
		"unknown total":   {answer(whole(aws.String("bytes 3-6/*")), nil), errRangeIgnored},
		"malformed":       {answer(whole(aws.String("items 3-6/10")), nil), errRangeIgnored},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := c.b.GetRange(t.Context(), "k", storage.Range{Offset: 3, Length: 4})
			assert.ErrorIs(t, err, c.want)
		})
	}
	_, _, err := answer(nil, nil).GetRange(t.Context(), "k", storage.Range{Offset: 0, Length: 0})
	assert.ErrorIs(t, err, storage.ErrValidation)
}

func TestParseContentRange(t *testing.T) {
	first, total, ok := parseContentRange("bytes 0-0/1")
	assert.True(t, ok)
	assert.Equal(t, [2]int64{0, 1}, [2]int64{first, total})
	for _, v := range []string{"", "bytes 5-4/10", "bytes 3-10/10", "bytes -1-2/10", "bytes 1-2", "bytes 1/10"} {
		_, _, ok := parseContentRange(v)
		assert.False(t, ok, v)
	}
}
