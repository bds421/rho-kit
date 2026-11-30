//go:build integration && s3

package storagetest

import (
	"context"
	"fmt"
	"testing"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/bds421/rho-kit/infra/storage/s3backend/v2"
)

// s3ServerImage is SeaweedFS, an S3-compatible server whose images are
// published by digest; MinIO no longer publishes its server images.
const s3ServerImage = "chrislusf/seaweedfs:4.54@sha256:4b42c212543a0acd4c0e675215ecdcaf62a186ef98def76c7e12701871222d15"

// StartSeaweedFS starts a SeaweedFS S3 endpoint of the calling test, for
// the conformance tests LocalStack ([StartS3]) does not model.
// The container is scoped to the calling test and terminated
// automatically.
func StartSeaweedFS(t *testing.T, bucket string) s3backend.Config {
	t.Helper()
	ctx := context.Background()
	const (
		accessKey = "rho-kit-s3-access"
		secretKey = "rho-kit-s3-secret-key-123456789"
	)
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		Started: true,
		ContainerRequest: testcontainers.ContainerRequest{
			Image: s3ServerImage, ExposedPorts: []string{"8333/tcp"},
			Cmd: []string{"server", "-dir=/data", "-s3", "-s3.port=8333", "-master.volumeSizeLimitMB=32"},
			Env: map[string]string{
				"AWS_ACCESS_KEY_ID": accessKey, "AWS_SECRET_ACCESS_KEY": secretKey,
				// SSE-S3, which s3backend asks for, needs a 32-byte key in
				// hex; this one is for the throwaway test server only.
				"WEED_S3_SSE_KEY": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", // gitleaks:allow throwaway test value
				// A bucket gets one volume instead of seven.
				"WEED_MASTER_VOLUME_GROWTH_COPY_1": "1",
			},
			Tmpfs:      map[string]string{"/data": "rw"},
			WaitingFor: wait.ForHTTP("/healthz").WithPort("8333/tcp"),
		},
	})
	if err != nil {
		t.Fatalf("storagetest: start the S3 server: %v", err)
	}
	t.Cleanup(func() {
		if err := container.Terminate(context.Background()); err != nil {
			t.Errorf("storagetest: terminate the S3 server: %v", err)
		}
	})
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("storagetest: get the S3 server's host: %v", err)
	}
	port, err := container.MappedPort(ctx, "8333/tcp")
	if err != nil {
		t.Fatalf("storagetest: get the S3 server's port: %v", err)
	}
	return s3backend.Config{
		Region: "us-east-1", Bucket: bucket, Endpoint: fmt.Sprintf("http://%s:%s", host, port.Port()),
		ForcePathStyle: true, AllowInsecureEndpoint: true, AccessKeyID: accessKey, SecretAccessKey: secretKey,
	}
}
