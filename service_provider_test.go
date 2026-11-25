package redis

import (
	"fmt"
	"io"
	"testing"
	"time"

	mocksconfig "github.com/goravel/framework/mocks/config"
	"github.com/goravel/framework/support/color"
	"github.com/goravel/framework/support/env"
	"github.com/redis/go-redis/v9"
	"github.com/spf13/cast"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type closeRecorder struct {
	redis.UniversalClient

	closeErr error
	entered  chan struct{}
	release  chan struct{}
	closed   int
}

func (c *closeRecorder) Close() error {
	c.closed++
	if c.entered != nil {
		close(c.entered)
		<-c.release
	}

	return c.closeErr
}

func TestServiceProvider_FlushState(t *testing.T) {
	tests := []struct {
		name         string
		closeErrs    map[string]error
		expectOutput string
	}{
		{name: "empty cache is safe"},
		{name: "closes every cached client", closeErrs: map[string]error{"default": nil, "cache": nil}},
		{
			name:         "close error warns and the flush completes",
			closeErrs:    map[string]error{"default": assert.AnError, "cache": nil},
			expectOutput: fmt.Sprintf(" WARNING  Failed to close redis connection [default] : %s\n", assert.AnError),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flushClients()
			t.Cleanup(flushClients)

			recorders := map[string]*closeRecorder{}
			for connection, err := range tt.closeErrs {
				recorder := &closeRecorder{closeErr: err}
				recorders[connection] = recorder
				clients.Store(connection, recorder)
			}

			provider := &ServiceProvider{}
			output := color.CaptureOutput(func(_ io.Writer) {
				provider.FlushState(nil)
				provider.FlushState(nil)
			})

			assert.Equal(t, tt.expectOutput, color.StripColor(output))
			for connection, recorder := range recorders {
				assert.Equal(t, 1, recorder.closed, connection)
			}
			clients.Range(func(key, _ any) bool {
				assert.Fail(t, "client cache is not empty", key)
				return true
			})
		})
	}
}

// mockClientConfig expects one client creation that reads the given database index.
// The optional onHost callback runs when the creation reads the host.
func mockClientConfig(mockConfig *mocksconfig.Config, docker *Docker, database int, onHost func()) {
	host := mockConfig.EXPECT().GetString(fmt.Sprintf("database.redis.%s.host", testConnection)).Return(docker.Config().Host)
	if onHost != nil {
		host.Run(func(string, ...string) { onHost() })
	}
	host.Once()
	mockConfig.EXPECT().GetString(fmt.Sprintf("database.redis.%s.port", testConnection), "6379").Return(cast.ToString(docker.Config().Port)).Once()
	mockConfig.EXPECT().GetString(fmt.Sprintf("database.redis.%s.username", testConnection)).Return(docker.Config().Username).Once()
	mockConfig.EXPECT().GetString(fmt.Sprintf("database.redis.%s.password", testConnection)).Return(docker.Config().Password).Once()
	mockConfig.EXPECT().GetInt(fmt.Sprintf("database.redis.%s.database", testConnection), 0).Return(database).Once()
	mockConfig.EXPECT().GetBool(fmt.Sprintf("database.redis.%s.cluster", testConnection), false).Return(false).Once()
	mockConfig.EXPECT().Get(fmt.Sprintf("database.redis.%s.tls", testConnection)).Return(nil).Once()
}

func clientInfo(t *testing.T, client redis.UniversalClient) string {
	info, err := client.Do(t.Context(), "CLIENT", "INFO").Text()
	require.NoError(t, err)

	return info
}

type lookupResult struct {
	client redis.UniversalClient
	err    error
}

func TestServiceProvider_FlushState_Lookup(t *testing.T) {
	if env.IsWindows() {
		t.Skip("Skipping tests of using docker")
	}

	tests := []struct {
		name string
	}{
		{name: "lookup waits for the flush and creates a fresh client"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flushClients()

			mockConfig := mocksconfig.NewConfig(t)
			docker := initDocker(mockConfig)
			t.Cleanup(func() { require.NoError(t, docker.Shutdown()) })
			t.Cleanup(flushClients)

			stale := &closeRecorder{entered: make(chan struct{}), release: make(chan struct{})}
			clients.Store("stale", stale)

			flushed := make(chan struct{})
			go func() {
				defer close(flushed)
				(&ServiceProvider{}).FlushState(nil)
			}()
			<-stale.entered

			// The flush holds the lock, so the lookup waits and reads the configuration only after the flush.
			mockClientConfig(mockConfig, docker, cast.ToInt(docker.Config().Database), nil)
			result := make(chan lookupResult, 1)
			go func() {
				client, err := GetClient(mockConfig, testConnection)
				result <- lookupResult{client: client, err: err}
			}()

			select {
			case early := <-result:
				assert.Fail(t, "lookup finished while the flush held the lock")
				result <- early
			case <-time.After(200 * time.Millisecond):
			}

			close(stale.release)
			<-flushed

			got := <-result
			require.NoError(t, got.err)
			require.NotNil(t, got.client)

			cached, ok := clients.Load(testConnection)
			require.True(t, ok)
			assert.Same(t, got.client, cached)
			assert.NoError(t, got.client.Ping(t.Context()).Err())
			assert.Equal(t, 1, stale.closed)
		})
	}
}

func TestServiceProvider_FlushState_CreationInProgress(t *testing.T) {
	if env.IsWindows() {
		t.Skip("Skipping tests of using docker")
	}

	tests := []struct {
		name string
	}{
		{name: "flush waits for the creation and closes the new client"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flushClients()

			mockConfig := mocksconfig.NewConfig(t)
			docker := initDocker(mockConfig)
			t.Cleanup(func() { require.NoError(t, docker.Shutdown()) })
			t.Cleanup(flushClients)

			// The creation pauses when it reads the host, which is before it stores the client.
			creating := make(chan struct{})
			finishCreation := make(chan struct{})
			mockClientConfig(mockConfig, docker, cast.ToInt(docker.Config().Database), func() {
				close(creating)
				<-finishCreation
			})

			created := make(chan lookupResult, 1)
			go func() {
				client, err := GetClient(mockConfig, testConnection)
				created <- lookupResult{client: client, err: err}
			}()
			<-creating

			flushed := make(chan struct{})
			go func() {
				defer close(flushed)
				(&ServiceProvider{}).FlushState(nil)
			}()

			select {
			case <-flushed:
				assert.Fail(t, "flush finished while a client creation was in progress")
			case <-time.After(200 * time.Millisecond):
			}

			close(finishCreation)
			<-flushed

			got := <-created
			require.NoError(t, got.err)
			require.NotNil(t, got.client)

			clients.Range(func(key, _ any) bool {
				assert.Fail(t, "client cache is not empty", key)
				return true
			})
			assert.ErrorIs(t, got.client.Ping(t.Context()).Err(), redis.ErrClosed)
		})
	}
}

func TestServiceProvider_FlushState_Recreate(t *testing.T) {
	if env.IsWindows() {
		t.Skip("Skipping tests of using docker")
	}

	tests := []struct {
		name           string
		databaseOffset int
	}{
		{name: "lookup after the flush reads the changed configuration", databaseOffset: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flushClients()

			mockConfig := mocksconfig.NewConfig(t)
			docker := initDocker(mockConfig)
			t.Cleanup(func() { require.NoError(t, docker.Shutdown()) })
			t.Cleanup(flushClients)

			database := cast.ToInt(docker.Config().Database)
			nextDatabase := database + tt.databaseOffset

			mockClientConfig(mockConfig, docker, database, nil)
			first, err := GetClient(mockConfig, testConnection)
			require.NoError(t, err)
			require.NotNil(t, first)
			assert.Contains(t, clientInfo(t, first), fmt.Sprintf("db=%d ", database))

			(&ServiceProvider{}).FlushState(nil)

			assert.ErrorIs(t, first.Ping(t.Context()).Err(), redis.ErrClosed)

			mockClientConfig(mockConfig, docker, nextDatabase, nil)
			second, err := GetClient(mockConfig, testConnection)
			require.NoError(t, err)
			require.NotNil(t, second)
			assert.NotSame(t, first, second)
			assert.NoError(t, second.Ping(t.Context()).Err())
			assert.Contains(t, clientInfo(t, second), fmt.Sprintf("db=%d ", nextDatabase))
		})
	}
}
