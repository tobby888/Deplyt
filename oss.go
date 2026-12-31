package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
)

const (
	archivePrefix          = "deplyt/photolib/"
	uploadStagingPrefix    = archivePrefix + "uploads/"
	dbSnapshotPrefix       = archivePrefix + "db-snapshots/"
	statePrefix            = archivePrefix + "state/"
	stateDeploymentsPrefix = statePrefix + "deployments/"
	stateAccessKey         = statePrefix + "access.json"

	ossUploadURLTTL = 30 * time.Minute
)

type ossObject struct {
	Key          string
	Size         int64
	LastModified time.Time
}

func dbSnapshotKey(deploymentID string) string {
	return dbSnapshotPrefix + deploymentID + ".sql.gz"
}

func dbBeforeRollbackKey(deploymentID string) string {
	return dbSnapshotPrefix + "before-rollback-" + deploymentID + ".sql.gz"
}

func stateDeploymentKey(deploymentID string) string {
	return stateDeploymentsPrefix + deploymentID + ".json"
}

type jarArchive struct {
	uploadClient           *oss.Client
	productionClient       *oss.Client
	useProductionForServer bool
	bucket                 string
}

func (a jarArchive) activeServerClient() *oss.Client {
	if a.useProductionForServer && a.productionClient != nil {
		return a.productionClient
	}
	return a.uploadClient
}

func archiveContentType(key string) string {
	if strings.HasSuffix(key, ".tar.gz") {
		return "application/gzip"
	}
	return "application/java-archive"
}

func newArchive(values map[string]string) (jarArchive, error) {
	for _, key := range []string{"OSS_BUCKET", "OSS_REGION"} {
		if values[key] == "" {
			return jarArchive{}, fmt.Errorf("%s is required", key)
		}
	}
	productionEndpoint := values["OSS_PRODUCTION_ENDPOINT"]
	if productionEndpoint != "" {
		origin, err := httpsOrigin(productionEndpoint)
		if err != nil {
			return jarArchive{}, errors.New("OSS_PRODUCTION_ENDPOINT must be an HTTPS origin")
		}
		for label := range strings.SplitSeq(strings.TrimPrefix(origin, "https://"), ".") {
			if label == "oss-accelerate" || label == "oss-accelerate-overseas" {
				return jarArchive{}, errors.New("OSS_PRODUCTION_ENDPOINT must not use an OSS transfer acceleration endpoint")
			}
		}
		productionEndpoint = origin
	}
	id, secret, role := values["OSS_ACCESS_KEY_ID"], values["OSS_ACCESS_KEY_SECRET"], values["OSS_ECS_RAM_ROLE"]
	var provider credentials.CredentialsProvider
	if role != "" {
		if id != "" || secret != "" {
			return jarArchive{}, errors.New("configure either OSS_ECS_RAM_ROLE or OSS AccessKey credentials")
		}
		provider = credentials.NewEcsRoleCredentialsProvider(credentials.EcsRamRole(role))
	} else {
		if id == "" || secret == "" {
			return jarArchive{}, errors.New("OSS archiving requires OSS_ECS_RAM_ROLE or both OSS AccessKey settings")
		}
		provider = credentials.NewStaticCredentialsProvider(id, secret)
	}
	cfg := oss.LoadDefaultConfig().
		WithRegion(values["OSS_REGION"]).
		WithCredentialsProvider(provider)
	uploadConfig := *cfg
	return jarArchive{
		uploadClient:           oss.NewClient(uploadConfig.WithUseAccelerateEndpoint(true)),
		productionClient:       oss.NewClient(cfg.WithEndpoint(productionEndpoint)),
		useProductionForServer: isLocalDeployConfig(values),
		bucket:                 values["OSS_BUCKET"],
	}, nil
}

func (a jarArchive) upload(ctx context.Context, key, sha256 string, file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	request := &oss.PutObjectRequest{
		Bucket:          oss.Ptr(a.bucket),
		Key:             oss.Ptr(key),
		ContentLength:   oss.Ptr(info.Size()),
		ContentType:     oss.Ptr(archiveContentType(key)),
		ForbidOverwrite: oss.Ptr("true"),
		Acl:             oss.ObjectACLPrivate,
		Metadata:        map[string]string{"sha256": sha256},
		Body:            file,
	}
	if key == eciObjectKey {
		request.ForbidOverwrite = nil
	}
	_, err = a.activeServerClient().PutObject(ctx, request)
	return err
}

func (a jarArchive) putECILibrary(ctx context.Context, name string, data []byte) error {
	sum := fmt.Sprintf("%x", sha256.Sum256(data))
	_, err := a.activeServerClient().PutObject(ctx, &oss.PutObjectRequest{
		Bucket:          oss.Ptr(a.bucket),
		Key:             oss.Ptr(archivePrefix + "eci/native/" + sum + "/" + name),
		ContentLength:   oss.Ptr(int64(len(data))),
		ContentType:     oss.Ptr("application/octet-stream"),
		ForbidOverwrite: oss.Ptr("true"),
		Acl:             oss.ObjectACLPrivate,
		Metadata:        map[string]string{"sha256": sum},
		Body:            bytes.NewReader(data),
	})
	var serviceError *oss.ServiceError
	if errors.As(err, &serviceError) && serviceError.Code == "FileAlreadyExists" {
		return nil // Already published by an earlier JAR with identical library bytes.
	}
	return err
}

func (a jarArchive) presignArtifactUploadURL(ctx context.Context, key, contentType string) (string, error) {
	result, err := a.uploadClient.Presign(ctx, &oss.PutObjectRequest{
		Bucket:      oss.Ptr(a.bucket),
		Key:         oss.Ptr(key),
		ContentType: oss.Ptr(contentType),
	}, func(options *oss.PresignOptions) { options.Expires = ossUploadURLTTL })
	if err != nil {
		return "", err
	}
	return result.URL, nil
}

func (a jarArchive) openObject(ctx context.Context, key string) (io.ReadCloser, error) {
	res, err := a.activeServerClient().GetObject(ctx, &oss.GetObjectRequest{
		Bucket: oss.Ptr(a.bucket),
		Key:    oss.Ptr(key),
	})
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

func (a jarArchive) copyArchive(ctx context.Context, sourceKey, destKey, sha256 string) error {
	_, err := a.activeServerClient().CopyObject(ctx, &oss.CopyObjectRequest{
		Bucket:            oss.Ptr(a.bucket),
		Key:               oss.Ptr(destKey),
		SourceBucket:      oss.Ptr(a.bucket),
		SourceKey:         oss.Ptr(sourceKey),
		ForbidOverwrite:   oss.Ptr("true"),
		Acl:               oss.ObjectACLPrivate,
		MetadataDirective: oss.Ptr("REPLACE"),
		ContentType:       oss.Ptr(archiveContentType(destKey)),
		Metadata:          map[string]string{"sha256": sha256},
	})
	return err
}

func (a jarArchive) deleteObject(ctx context.Context, key string) error {
	_, err := a.activeServerClient().DeleteObject(ctx, &oss.DeleteObjectRequest{
		Bucket: oss.Ptr(a.bucket),
		Key:    oss.Ptr(key),
	})
	return err
}

func (a jarArchive) downloadURL(ctx context.Context, key string) (string, error) {
	result, err := a.productionClient.Presign(ctx, &oss.GetObjectRequest{Bucket: oss.Ptr(a.bucket), Key: oss.Ptr(key)},
		func(options *oss.PresignOptions) { options.Expires = deployTimeout })
	if err != nil {
		return "", err
	}
	return result.URL, nil
}

func (a jarArchive) uploadURL(ctx context.Context, key string) (string, error) {
	result, err := a.productionClient.Presign(ctx, &oss.PutObjectRequest{
		Bucket:      oss.Ptr(a.bucket),
		Key:         oss.Ptr(key),
		ContentType: oss.Ptr("application/gzip"),
	}, func(options *oss.PresignOptions) { options.Expires = deployTimeout })
	if err != nil {
		return "", err
	}
	return result.URL, nil
}

func (a jarArchive) listObjects(ctx context.Context, prefix string) ([]ossObject, error) {
	var objects []ossObject
	var continuation *string
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, err := a.activeServerClient().ListObjectsV2(ctx, &oss.ListObjectsV2Request{
			Bucket:            oss.Ptr(a.bucket),
			Prefix:            oss.Ptr(prefix),
			MaxKeys:           1000,
			ContinuationToken: continuation,
		})
		if err != nil {
			return nil, err
		}
		for _, item := range res.Contents {
			if item.Key == nil || *item.Key == "" {
				continue
			}
			var modified time.Time
			if item.LastModified != nil {
				modified = item.LastModified.UTC()
			}
			objects = append(objects, ossObject{
				Key:          *item.Key,
				Size:         item.Size,
				LastModified: modified,
			})
		}
		if !res.IsTruncated || res.NextContinuationToken == nil || *res.NextContinuationToken == "" {
			return objects, nil
		}
		continuation = res.NextContinuationToken
	}
}

func (a jarArchive) getObject(ctx context.Context, key string, maxBytes int64) ([]byte, error) {
	res, err := a.activeServerClient().GetObject(ctx, &oss.GetObjectRequest{
		Bucket: oss.Ptr(a.bucket),
		Key:    oss.Ptr(key),
	})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("OSS object %s exceeds %d bytes limit", key, maxBytes)
	}
	return data, nil
}

func (a jarArchive) putJSON(ctx context.Context, key string, data []byte) error {
	_, err := a.activeServerClient().PutObject(ctx, &oss.PutObjectRequest{
		Bucket:        oss.Ptr(a.bucket),
		Key:           oss.Ptr(key),
		ContentLength: oss.Ptr(int64(len(data))),
		ContentType:   oss.Ptr("application/json; charset=utf-8"),
		Acl:           oss.ObjectACLPrivate,
		Body:          bytes.NewReader(data),
	})
	return err
}
