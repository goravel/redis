package redis

import (
	"context"
	"crypto/tls"
	"fmt"
	"sync"
	"time"

	"github.com/goravel/framework/contracts/config"
	"github.com/goravel/framework/support/color"
	"github.com/redis/go-redis/v9"
)

// Global map to store Redis client connections.
// Keyed by the connection name defined in the config.
var (
	clients sync.Map
	mu      sync.Mutex
)

// GetClient returns a Redis client for the specified connection name.
// It uses a cached instance if one already exists for the name, otherwise,
// it creates, caches, and returns a new one. It is thread-safe.
// Returns an error if the client cannot be created or configured correctly.
func GetClient(config config.Config, connection string) (redis.UniversalClient, error) {
	// Try to load existing client from sync.Map
	if client, ok := clients.Load(connection); ok {
		return client.(redis.UniversalClient), nil
	}

	mu.Lock()
	defer mu.Unlock()

	// Another goroutine might have created the client while we were waiting for the lock.
	if client, ok := clients.Load(connection); ok {
		return client.(redis.UniversalClient), nil
	}

	// Create new client
	newClient, err := createClient(config, connection)
	if err != nil {
		return nil, err
	}

	if newClient != nil {
		clients.Store(connection, newClient)
	}

	return newClient, nil
}

// flushClients closes every cached client and empties the cache. It holds the
// cache lock, so a lookup that waits for the lock creates its client after the
// flush. A close error prints a warning and does not stop the flush.
func flushClients() {
	mu.Lock()
	defer mu.Unlock()

	clients.Range(func(key, value any) bool {
		if err := value.(redis.UniversalClient).Close(); err != nil {
			color.Warningf("Failed to close redis connection [%v] : %s\n", key, err)
		}
		clients.Delete(key)

		return true
	})
}

// createClient initializes a new Redis client based on configuration.
// It performs a PING check to ensure connectivity.
func createClient(config config.Config, connection string) (redis.UniversalClient, error) {
	configPrefix := fmt.Sprintf("database.redis.%s", connection)
	host := config.GetString(fmt.Sprintf("%s.host", configPrefix))
	if host == "" {
		return nil, fmt.Errorf("redis host is not configured for connection [%s] at path '%s.host'", connection, configPrefix)
	}

	port := config.GetString(fmt.Sprintf("%s.port", configPrefix), "6379")
	username := config.GetString(fmt.Sprintf("%s.username", configPrefix))
	password := config.GetString(fmt.Sprintf("%s.password", configPrefix))
	db := config.GetInt(fmt.Sprintf("%s.database", configPrefix), 0)
	cluster := config.GetBool(fmt.Sprintf("%s.cluster", configPrefix), false)

	options := &redis.UniversalOptions{
		Addrs:           []string{fmt.Sprintf("%s:%s", host, port)},
		Username:        username,
		Password:        password,
		DB:              db,
		IsClusterMode:   cluster,
		DisableIdentity: true,
	}

	tlsConfigRaw := config.Get(fmt.Sprintf("%s.tls", configPrefix))
	if tlsConfig, ok := tlsConfigRaw.(*tls.Config); ok && tlsConfig != nil {
		options.TLSConfig = tlsConfig
	}

	client := redis.NewUniversalClient(options)

	// Verify the connection using PING with a timeout
	pingCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if status := client.Ping(pingCtx); status.Err() != nil {
		// Close the client if ping fails to release resources
		// _ = client.Close() // Ignore close error as the connection likely failed anyway
		color.Warningf("Failed to connect to redis connection [%s] : %s\n", connection, status.Err())

		// We want to initialize the Cache instance even if the connection is not successful, because the Cache.Docker function may be called in this situation.
		return nil, nil
	}

	return client, nil
}
