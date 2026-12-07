package service

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
)

type checkFunc func(context.Context) error

type dependencies struct {
	checks []checkFunc
	redis  *redis.Client
}

func configuredDependencies(ctx context.Context) (dependencies, error) {
	endpoints, err := dependencyURLs(os.Getenv("READINESS_URLS"))
	if err != nil {
		return dependencies{}, err
	}
	deps := dependencies{}
	for _, endpoint := range endpoints {
		deps.checks = append(deps.checks, func(ctx context.Context) error {
			return probe(ctx, endpoint, client)
		})
	}
	if dsn := os.Getenv("POSTGRES_DSN"); dsn != "" {
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			return dependencies{}, errors.New("invalid POSTGRES_DSN")
		}
		deps.checks = append(deps.checks, func(ctx context.Context) error {
			return pingPostgres(ctx, cfg)
		})
	}
	var redisOptions *redis.Options
	if rawURL := os.Getenv("REDIS_URL"); rawURL != "" {
		redisOptions, err = redis.ParseURL(rawURL)
		if err != nil {
			return dependencies{}, errors.New("invalid REDIS_URL")
		}
	}
	bucket := os.Getenv("S3_BUCKET")
	endpoint := os.Getenv("S3_ENDPOINT")
	if (bucket == "") != (endpoint == "") {
		return dependencies{}, errors.New("S3_BUCKET and S3_ENDPOINT must be set together")
	}
	if bucket != "" {
		endpoints, err := dependencyURLs(endpoint)
		if err != nil || len(endpoints) != 1 {
			return dependencies{}, errors.New("S3_ENDPOINT must be one absolute HTTP(S) URL")
		}
		region := os.Getenv("AWS_REGION")
		if region == "" {
			return dependencies{}, errors.New("AWS_REGION is required for S3 readiness")
		}
		cfg, err := config.LoadDefaultConfig(
			ctx,
			config.WithHTTPClient(client),
			config.WithRegion(region),
			config.WithRetryMaxAttempts(1),
		)
		if err != nil {
			return dependencies{}, errors.New("invalid AWS configuration for S3 readiness")
		}
		s3Client := s3.NewFromConfig(cfg, func(options *s3.Options) {
			options.BaseEndpoint = aws.String(endpoints[0])
			options.UsePathStyle = true
		})
		deps.checks = append(deps.checks, func(ctx context.Context) error {
			_, err := s3Client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)})
			if err != nil {
				return fmt.Errorf("head s3 bucket: %w", err)
			}
			return nil
		})
	}
	// Open the owning client only after all fallible startup setup succeeds.
	if redisOptions != nil {
		redisOptions.ContextTimeoutEnabled = true
		redisOptions.DialTimeout = probeTimeout
		redisOptions.ReadTimeout = probeTimeout
		redisOptions.WriteTimeout = probeTimeout
		redisOptions.PoolTimeout = probeTimeout
		redisOptions.DialerRetries = 1
		redisOptions.MaxRetries = -1
		redisOptions.MinIdleConns = 0
		redisOptions.PipelinePoolSize = -1
		redisOptions.MaintNotificationsConfig = &maintnotifications.Config{Mode: maintnotifications.ModeDisabled}
		redisOptions.DisableIdentity = true
		redisClient := redis.NewClient(redisOptions)
		deps.redis = redisClient
		deps.checks = append(deps.checks, func(ctx context.Context) error {
			if err := redisClient.Ping(ctx).Err(); err != nil {
				return fmt.Errorf("ping redis: %w", err)
			}
			return nil
		})
	}
	return deps, nil
}

func (d dependencies) close() error {
	if d.redis != nil {
		if err := d.redis.Close(); err != nil {
			return fmt.Errorf("close redis: %w", err)
		}
	}
	return nil
}

func pingPostgres(ctx context.Context, cfg *pgx.ConnConfig) (err error) {
	conn, err := pgx.ConnectConfig(ctx, cfg)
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
