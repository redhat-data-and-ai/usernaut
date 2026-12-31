package redis

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewRedisInstanceWithInvalidConfig(t *testing.T) {
	redis, err := NewCache(&Config{
		Host: "fakelocalhost",
		Port: "6379",
	})

	// since redis server is not running it will return error
	assert.NotNil(t, err)
	assert.Nil(t, redis)
}

func TestNewRedisInstance_SetGet(t *testing.T) {
	// Create a miniredis server
	srv, err := miniredis.Run()
	if err != nil {
		t.Fatalf("Error starting miniredis server: %v", err)
	}
	defer srv.Close()

	config := &Config{
		Host: srv.Host(),
		Port: srv.Port(),
	}

	cache, err := NewCache(config)
	assert.Nil(t, err)
	assert.NotNil(t, cache)

	err = cache.Set(context.Background(), "test-key", "test-set-val", time.Minute)
	assert.Nil(t, err)

	val, err := cache.Get(context.Background(), "test-key")
	assert.Nil(t, err)
	assert.Equal(t, "test-set-val", val)

	err = cache.Delete(context.Background(), "test-key")
	assert.Nil(t, err)

	val, err = cache.Get(context.Background(), "test-key")
	assert.NotNil(t, err)
	assert.Equal(t, "", val)
}

func TestNewCacheTLS(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	caFile := filepath.Join(t.TempDir(), "redis.pem")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))

	srv, err := miniredis.RunTLS(&tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:   tls.VersionTLS12,
	})
	require.NoError(t, err)
	defer srv.Close()
	srv.RequireUserAuth("cache", "test-password")
	config := Config{
		Host:     srv.Host(),
		Port:     srv.Port(),
		Username: "cache",
		Password: "test-password",
		Database: 2,
		TLS:      &TLSConfig{Enabled: true, CAFile: caFile},
	}

	t.Run("trusted certificate", func(t *testing.T) {
		cache, err := NewCache(&config)
		require.NoError(t, err)
		defer func() { assert.NoError(t, cache.Disconnect()) }()

		require.NoError(t, cache.Set(t.Context(), "key", "value", time.Minute))
		value, err := cache.Get(t.Context(), "key")
		require.NoError(t, err)
		assert.Equal(t, "value", value)
		assert.True(t, srv.DB(2).Exists("key"))
	})

	t.Run("untrusted certificate", func(t *testing.T) {
		cfg := config
		cfg.TLS = &TLSConfig{Enabled: true}
		cache, err := NewCache(&cfg)
		assert.ErrorAs(t, err, new(*tls.CertificateVerificationError))
		assert.Nil(t, cache)
	})
}

func TestNewCacheInvalidCAFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ca.pem")
	config := &Config{TLS: &TLSConfig{Enabled: true, CAFile: path}}
	cache, err := NewCache(config)
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.Nil(t, cache)

	require.NoError(t, os.WriteFile(path, []byte("invalid certificate"), 0600))
	cache, err = NewCache(config)
	assert.ErrorContains(t, err, "no valid PEM certificates")
	assert.Nil(t, cache)
}

func TestNewCacheTLSWithPlaintextServer(t *testing.T) {
	srv := miniredis.RunT(t)
	config := &Config{
		Host: srv.Host(),
		Port: srv.Port(),
		TLS:  &TLSConfig{Enabled: true},
	}
	cache, err := NewCache(config)
	assert.ErrorContains(t, err, "ping failed")
	assert.Nil(t, cache)

	config.TLS = &TLSConfig{Enabled: false, CAFile: "unused.pem"}
	cache, err = NewCache(config)
	require.NoError(t, err)
	assert.NoError(t, cache.Disconnect())
}

func TestRedisCacheGetByPattern(t *testing.T) {
	// Create a miniredis server
	srv, err := miniredis.Run()
	if err != nil {
		t.Fatalf("Error starting miniredis server: %v", err)
	}
	defer srv.Close()

	config := &Config{
		Host: srv.Host(),
		Port: srv.Port(),
	}

	cache, err := NewCache(config)
	assert.Nil(t, err)
	assert.NotNil(t, cache)

	// Set multiple keys with a pattern
	err = cache.Set(context.Background(), "user:1", "value1", time.Minute)
	assert.Nil(t, err)
	err = cache.Set(context.Background(), "user:2", "value2", time.Minute)
	assert.Nil(t, err)
	err = cache.Set(context.Background(), "user:3", "value3", time.Minute)
	assert.Nil(t, err)
	err = cache.Set(context.Background(), "other:1", "othervalue", time.Minute)
	assert.Nil(t, err)

	// Test GetLike with pattern
	values, err := cache.GetByPattern(context.Background(), "user:*")
	assert.Nil(t, err)
	assert.Equal(t, 3, len(values))

	// Convert to string slice for easier comparison
	stringValues := make([]string, 0, len(values))
	for _, v := range values {
		stringValues = append(stringValues, v.(string))
	}

	// Check that all user values are present
	assert.Contains(t, stringValues, "value1")
	assert.Contains(t, stringValues, "value2")
	assert.Contains(t, stringValues, "value3")
	assert.NotContains(t, stringValues, "othervalue")

	// Test with non-matching pattern
	values, err = cache.GetByPattern(context.Background(), "nonexistent:*")
	assert.Nil(t, err)
	assert.Equal(t, 0, len(values))
}

type stubRedisClient struct {
	redis.UniversalClient
	pingErr    error
	closeErr   error
	closeCalls int
}

func (s *stubRedisClient) Ping(_ context.Context) *redis.StatusCmd {
	return redis.NewStatusResult("", s.pingErr)
}

func (s *stubRedisClient) Close() error {
	s.closeCalls++
	return s.closeErr
}

func TestNewCachePingFailureCleanup(t *testing.T) {
	t.Run("ping succeeds", func(t *testing.T) {
		stub := &stubRedisClient{}
		cache, err := newCache(t.Context(), stub)
		require.NoError(t, err)
		require.NotNil(t, cache)
		assert.Equal(t, 0, stub.closeCalls)
	})

	t.Run("ping fails and close succeeds", func(t *testing.T) {
		pingErr := errors.New("connection refused")
		stub := &stubRedisClient{pingErr: pingErr}

		cache, err := newCache(t.Context(), stub)
		assert.Nil(t, cache)
		require.Error(t, err)
		assert.Equal(t, 1, stub.closeCalls)
		assert.ErrorIs(t, err, pingErr)
		assert.ErrorContains(t, err, "ping failed")
		assert.NotContains(t, err.Error(), "close")
	})

	t.Run("ping fails and close fails", func(t *testing.T) {
		pingErr := errors.New("connection refused")
		closeErr := errors.New("close broken")
		stub := &stubRedisClient{pingErr: pingErr, closeErr: closeErr}

		cache, err := newCache(t.Context(), stub)
		assert.Nil(t, cache)
		require.Error(t, err)
		assert.Equal(t, 1, stub.closeCalls)
		assert.ErrorIs(t, err, pingErr)
		assert.ErrorIs(t, err, closeErr)
		assert.ErrorContains(t, err, "ping failed")
		assert.ErrorContains(t, err, "failed to close redis client")
	})
}
