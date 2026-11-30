//go:build integration && s3

package storagetest

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/infra/storage/s3backend/v2"
	"github.com/bds421/rho-kit/infra/v2/storage"
)

func TestS3PutLargerThanAStreamingChunk(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// A 24 MiB object: S3-compatible servers have refused the AWS SDK's
	// optional aws-chunked checksum stream at this size ("chunk too big").
	config := NewS3Bucket(t, StartSeaweedFS(t, "rho-kit-large-put"))
	backend, err := s3backend.NewContext(ctx, config)
	require.NoError(t, err)

	const size = 24 << 20
	payload := bytes.Repeat([]byte("rho-kit-large-put"), size/len("rho-kit-large-put")+1)[:size]
	require.NoError(t, backend.Put(ctx, "large/object", bytes.NewReader(payload), storage.ObjectMeta{
		ContentType: "application/octet-stream", Size: size,
	}))
	reader, metadata, err := backend.Get(ctx, "large/object")
	require.NoError(t, err)
	retained, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, int64(size), metadata.Size)
	require.Equal(t, payload, retained)
}
