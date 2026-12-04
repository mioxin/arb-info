package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

type checkFunc func(context.Context) error

type dependencies struct {
	endpoints  []string
	httpClient *http.Client
	checks     []checkFunc
}

func configuredDependencies() (dependencies, error) {
	endpoints, err := dependencyURLs(os.Getenv("READINESS_URLS"))
	if err != nil {
		return dependencies{}, err
	}
	deps := dependencies{
		endpoints:  endpoints,
		httpClient: client,
		checks:     []checkFunc{},
	}
	if dsn := os.Getenv("POSTGRES_DSN"); dsn != "" {
		if _, err := pgx.ParseConfig(dsn); err != nil {
			return dependencies{}, fmt.Errorf("parse POSTGRES_DSN: %w", err)
		}
		deps.checks = append(deps.checks, func(ctx context.Context) error {
			return pingPostgres(ctx, dsn)
		})
	}
	if rawURL := os.Getenv("REDIS_URL"); rawURL != "" {
		options, err := redis.ParseURL(rawURL)
		if err != nil {
			return dependencies{}, fmt.Errorf("parse REDIS_URL: %w", err)
		}
		deps.checks = append(deps.checks, func(ctx context.Context) error {
			return pingRedis(ctx, options)
		})
	}
	bucket := os.Getenv("S3_BUCKET")
	endpoint := os.Getenv("S3_ENDPOINT")
	if (bucket == "") != (endpoint == "") {
		return dependencies{}, errors.New("S3_BUCKET and S3_ENDPOINT must be set together")
	}
	if bucket != "" {
		if _, err := dependencyURLs(endpoint); err != nil {
			return dependencies{}, fmt.Errorf("invalid S3_ENDPOINT: %w", err)
		}
		region := os.Getenv("AWS_REGION")
		if region == "" {
			return dependencies{}, errors.New("AWS_REGION is required for S3 readiness")
		}
		deps.checks = append(deps.checks, func(ctx context.Context) error {
			return pingS3(ctx, endpoint, bucket, region)
		})
	}
	return deps, nil
}

func pingPostgres(ctx context.Context, dsn string) (err error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("connect postgres: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeTimeout)
		defer cancel()
		if closeErr := conn.Close(closeCtx); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close postgres: %w", closeErr))
		}
	}()
	if err := conn.Ping(ctx); err != nil {
		return fmt.Errorf("ping postgres: %w", err)
	}
	return nil
}

func pingRedis(ctx context.Context, options *redis.Options) (err error) {
	client := redis.NewClient(options)
	defer func() {
		if closeErr := client.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close redis: %w", closeErr))
		}
	}()
	if err := client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("ping redis: %w", err)
	}
	return nil
}

func pingS3(ctx context.Context, endpoint, bucket, region string) error {
	cfg, err := config.LoadDefaultConfig(
		ctx,
		config.WithHTTPClient(client),
		config.WithRegion(region),
		config.WithRetryMaxAttempts(1),
	)
	if err != nil {
		return fmt.Errorf("load s3 configuration: %w", err)
	}
	client := s3.NewFromConfig(cfg, func(options *s3.Options) {
		options.BaseEndpoint = aws.String(endpoint)
		options.UsePathStyle = true
	})
	if _, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)}); err != nil {
		return fmt.Errorf("head s3 bucket: %w", err)
	}
	return nil
}
