package mapping

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/redis/go-redis/v9"

	"starbridge/internal/config"
)

type statePersistence interface {
	Load() ([]byte, error)
	Save([]byte) error
	Close() error
}

type filePersistence struct {
	path string
}

func newFilePersistence(path string) *filePersistence {
	return &filePersistence{path: path}
}

func (p *filePersistence) Load() ([]byte, error) {
	data, err := os.ReadFile(p.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

func (p *filePersistence) Save(data []byte) error {
	if err := os.MkdirAll(filepath.Dir(p.path), 0o750); err != nil {
		return fmt.Errorf("create mapping state directory: %w", err)
	}
	tmp := p.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p.path); err == nil {
		return nil
	}
	if err := os.Remove(p.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(tmp, p.path)
}

func (*filePersistence) Close() error { return nil }

type redisPersistence struct {
	client       *redis.Client
	key          string
	fallbackFile string
}

func newRedisPersistence(options config.MappingRedisConfig, fallbackFile string) (*redisPersistence, error) {
	client := redis.NewClient(&redis.Options{
		Addr:     options.Address,
		Username: options.Username,
		Password: options.Password,
		DB:       options.DB,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("connect mapping Redis: %w", err)
	}
	return &redisPersistence{client: client, key: options.Key, fallbackFile: fallbackFile}, nil
}

func (p *redisPersistence) Load() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data, err := p.client.Get(ctx, p.key).Bytes()
	if errors.Is(err, redis.Nil) {
		if p.fallbackFile == "" {
			return nil, nil
		}
		fallback, fileErr := os.ReadFile(p.fallbackFile)
		if errors.Is(fileErr, os.ErrNotExist) {
			return nil, nil
		}
		return fallback, fileErr
	}
	return data, err
}

func (p *redisPersistence) Save(data []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return p.client.Set(ctx, p.key, data, 0).Err()
}

func (p *redisPersistence) Close() error {
	return p.client.Close()
}
