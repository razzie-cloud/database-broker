package nats

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

func TestPrepareIdentity(t *testing.T) {
	root := t.TempDir()
	legacy := filepath.Join(root, "legacy")
	dir := filepath.Join(root, "identity")
	data := filepath.Join(root, "data")
	require.NoError(t, os.Mkdir(data, 0700))
	require.NoError(t, Prepare(dir, data, legacy))
	first, err := readIdentity(dir)
	require.NoError(t, err)
	require.NoError(t, Prepare(dir, data, legacy))
	same, err := readIdentity(dir)
	require.NoError(t, err)
	require.Equal(t, first, same)
	public, err := os.ReadFile(filepath.Join(data, "nats.conf"))
	require.NoError(t, err)
	require.True(t, bytes.Equal(public, []byte(first.Config)))
	require.ErrorContains(t, Prepare(filepath.Join(root, "missing"), data, legacy), "restore its original identity")

	require.NoError(t, Init(legacy))
	require.ErrorContains(t, Prepare(filepath.Join(root, "missing"), data, legacy), "different identity")
	oldData := filepath.Join(root, "old-data")
	require.NoError(t, os.MkdirAll(filepath.Join(oldData, "resolver"), 0700))
	imported := filepath.Join(root, "imported")
	require.NoError(t, Prepare(imported, oldData, legacy))
	old, err := readIdentity(legacy)
	require.NoError(t, err)
	migrated, err := readIdentity(imported)
	require.NoError(t, err)
	require.Equal(t, old, migrated)
}

func TestProvisionJetStreamAccounts(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "identity")
	require.NoError(t, Init(configDir))
	require.Error(t, Init(configDir))
	config, err := os.ReadFile(filepath.Join(configDir, "nats.conf"))
	require.NoError(t, err)
	testConfig := strings.NewReplacer(
		"port: 4222", "host: 127.0.0.1\nport: -1",
		"127.0.0.1:8222", "127.0.0.1:-1",
		"/data/", filepath.ToSlash(root)+"/",
	).Replace(string(config))
	configPath := filepath.Join(root, "server.conf")
	require.NoError(t, os.WriteFile(configPath, []byte(testConfig), 0600))

	start := func() *server.Server {
		opts, err := server.ProcessConfigFile(configPath)
		require.NoError(t, err)
		s, err := server.NewServer(opts)
		require.NoError(t, err)
		go s.Start()
		t.Cleanup(func() { s.Shutdown(); s.WaitForShutdown() })
		require.True(t, s.ReadyForConnections(5*time.Second))
		return s
	}
	open := func(s *server.Server) *Adapter {
		a, err := New(s.ClientURL(), filepath.Join(configDir, "broker.json"))
		require.NoError(t, err)
		t.Cleanup(func() { a.Close() })
		return a
	}

	s := start()
	anonymous, err := nats.Connect(s.ClientURL())
	if anonymous != nil {
		anonymous.Close()
	}
	require.Error(t, err)
	a, second := open(s), open(s)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	require.NoError(t, a.Ping(ctx))

	// Simulate a stopped replica after it made a reservation.
	require.NoError(t, a.reserve(ctx, "second"))
	names, err := a.GetInstances(ctx)
	require.NoError(t, err)
	require.Empty(t, names)

	var wg sync.WaitGroup
	instances := make([]instance, 12)
	errs := make([]error, len(instances))
	replicas := []*Adapter{a, second}
	for i := range instances {
		wg.Go(func() {
			record, err := replicas[i%len(replicas)].GetOrCreateInstance(ctx, "first")
			errs[i] = err
			if err == nil {
				instances[i] = record.(instance)
			}
		})
	}
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "caller %d", i)
		require.Equal(t, instances[0], instances[i])
	}
	first := instances[0]
	retried, err := second.GetOrCreateInstance(ctx, "second")
	require.NoError(t, err)
	other := retried.(instance)
	require.NotEqual(t, first.Account, other.Account)
	names, err = second.GetInstances(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"first", "second"}, names)

	jetStream := func(i instance) jetstream.JetStream {
		nc, err := dial(i.URI, i.Credentials)
		require.NoError(t, err)
		t.Cleanup(nc.Close)
		js, err := jetstream.New(nc)
		require.NoError(t, err)
		return js
	}
	firstJS, otherJS := jetStream(first), jetStream(other)
	stream := jetstream.StreamConfig{Name: "EVENTS", Subjects: []string{"events"}}
	_, err = firstJS.CreateStream(ctx, stream)
	require.NoError(t, err)
	_, err = firstJS.Publish(ctx, "events", []byte("first"))
	require.NoError(t, err)
	_, err = otherJS.Stream(ctx, "EVENTS")
	require.ErrorIs(t, err, jetstream.ErrStreamNotFound)
	isolated, err := otherJS.CreateStream(ctx, stream)
	require.NoError(t, err)
	info, err := isolated.Info(ctx)
	require.NoError(t, err)
	require.Zero(t, info.State.Msgs)

	s.Shutdown()
	s.WaitForShutdown()
	restarted := open(start())
	record, err := restarted.GetOrCreateInstance(ctx, "first")
	require.NoError(t, err)
	persisted := record.(instance)
	require.Equal(t, first.Account, persisted.Account)
	require.Equal(t, first.Credentials, persisted.Credentials)
	reopened, err := jetStream(persisted).Stream(ctx, "EVENTS")
	require.NoError(t, err)
	msg, err := reopened.GetMsg(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, "first", string(msg.Data))
}
