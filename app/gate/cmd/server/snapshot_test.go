package main

import (
	"bytes"
	"errors"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
	"github.com/go-kratos/kratos/v3/config/file"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/stretchr/testify/require"
)

//nolint:paralleltest // mutates process-wide PANTHEON_* env vars
func TestSnapshotConfigKratosEquivalence(t *testing.T) {
	clearGateStartupEnv(t)

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(`
label:
  service: "${SERVICE:janus.gate.interface}"
  profile: "${PROFILE:DEV}"
  color: "${COLOR:local}"
  node: "${NODE}"
  zone: 7
  encrypted: true
  language: "${LANGUAGE:en}"
trace:
  endpoint: "${TRACE_ENDPOINT:http://localhost:14268/api/traces}"
log:
  type: zap
  level: info
compress:
  weak: 1024
  strong: 2048
server:
  health: "127.0.0.1:8000"
  tcp: { addr: "127.0.0.1:7001" }
  ws: { addr: "127.0.0.1:7002", path: "/ws" }
  kcp: { addr: "127.0.0.1:7003" }
  http: { addr: "127.0.0.1:8100" }
  grpc: { addr: "127.0.0.1:9100" }
data:
  redis: { addr: "${custom.redis_addr:127.0.0.1:6379}" }
unknown_top_level:
  nested: "ignored-by-protojson"
`), 0o600))
	// JSON overlay merges deeply with config.yaml without clobbering sibling keys.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "extra.json"), []byte(`{
  "label": {
    "version": "v1.2.3-zone-${label.zone:0}-enc-${label.encrypted:false}"
  },
  "extra_flag": "${ABSENT_NO_DEFAULT}"
}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "registry.yaml"), []byte(`
etcd:
  endpoints:
    - "${ETCD_ADDR:127.0.0.1:2379}"
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "secret.yaml"), []byte(`
account_aes_key: "aes-key"
server_cert_private_key: "server-key"
client_cert: "client-cert"
`), 0o600))
	// Hidden files and subdirectories are ignored by Kratos file.NewSource.
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".hidden.yaml"), []byte("label: [corrupt\n"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "subdir"), 0o700))

	t.Setenv("PANTHEON_PROFILE", "PROD")
	t.Setenv("PANTHEON_COLOR", "canary")
	t.Setenv("PANTHEON_ETCD_ADDR", "10.0.0.10:2379")
	t.Setenv("PANTHEON_custom.redis_addr", "10.0.0.11:6379")

	c := newSnapshotConfig(
		env.NewSource(profile.OrgPrefix),
		file.NewSource(dir),
	)
	require.NoError(t, c.Load())

	var (
		bc  conf.Bootstrap
		rc  conf.Registry
		sc  conf.Secret
		raw map[string]any
	)
	require.NoError(t, c.Scan(&bc))
	require.NoError(t, c.Scan(&rc))
	require.NoError(t, c.Scan(&sc))
	require.NoError(t, c.Scan(&raw))
	require.NoError(t, c.Close())

	require.Equal(t, "janus.gate.interface", bc.GetLabel().GetService())
	require.Equal(t, "PROD", bc.GetLabel().GetProfile())
	require.Equal(t, "canary", bc.GetLabel().GetColor())
	require.Empty(t, bc.GetLabel().GetNode())
	require.Equal(t, "v1.2.3-zone-7-enc-true", bc.GetLabel().GetVersion())
	require.Equal(t, "http://localhost:14268/api/traces", bc.GetTrace().GetEndpoint())
	require.Equal(t, "10.0.0.11:6379", bc.GetData().GetRedis().GetAddr())
	require.Equal(t, []string{"10.0.0.10:2379"}, rc.GetEtcd().GetEndpoints())
	require.Equal(t, "aes-key", sc.GetAccountAesKey())
	require.Empty(t, raw["extra_flag"])
}

func TestSnapshotConfigErrorsAndLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("scan before load fails", func(t *testing.T) {
		t.Parallel()
		c := newSnapshotConfig()
		var out map[string]any
		require.Error(t, c.Scan(&out))
	})

	t.Run("nil source fails load", func(t *testing.T) {
		t.Parallel()
		c := newSnapshotConfig(nil)
		require.Error(t, c.Load())
	})

	t.Run("unsupported extension fails config_load", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yml"), []byte("label:\n  profile: DEV\n"), 0o600))
		_, stage, err := loadGateConfig(dir)
		require.Error(t, err)
		require.Equal(t, stageConfigLoad, stage)
	})

	t.Run("corrupt json fails config_load", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"label":`), 0o600))
		_, stage, err := loadGateConfig(dir)
		require.Error(t, err)
		require.Equal(t, stageConfigLoad, stage)
	})

	t.Run("empty yaml loads empty snapshot", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), nil, 0o600))
		snap, stage, err := loadGateConfig(dir)
		require.NoError(t, err)
		require.Empty(t, stage)
		require.NotNil(t, snap)
		require.Error(t, validateRequiredConfig(snap))
	})

	t.Run("failed reload clears prior state without calling watch", func(t *testing.T) {
		t.Parallel()
		shouldFail := false
		src := &stubConfigSource{
			load: func() ([]*config.KeyValue, error) {
				if shouldFail {
					return nil, errors.New("reload failed")
				}
				return []*config.KeyValue{{Key: "a.b", Value: []byte("1")}}, nil
			},
		}
		c := newSnapshotConfig(src)
		require.NoError(t, c.Load())

		shouldFail = true
		require.Error(t, c.Load())
		var out map[string]any
		require.Error(t, c.Scan(&out))
		require.Zero(t, src.watchCalls.Load())
	})

	t.Run("convertSnapshotMap normalizes map[any]any and bytes", func(t *testing.T) {
		t.Parallel()
		got := convertSnapshotMap(map[any]any{
			1:      []byte("bytes-val"),
			"list": []any{map[any]any{true: []byte("nested")}},
		})
		require.Equal(t, map[string]any{
			"1":    "bytes-val",
			"list": []any{map[string]any{"true": "nested"}},
		}, got)
	})

	t.Run("nested list placeholders match Kratos non-recursive slice semantics", func(t *testing.T) {
		t.Parallel()
		src := &stubConfigSource{
			load: func() ([]*config.KeyValue, error) {
				return []*config.KeyValue{
					{Key: "VAL", Value: []byte("resolved")},
					{
						Key:    "nested.yaml",
						Format: "yaml",
						Value: []byte(`
flat:
  - "${VAL:fallback}"
  - inner: "${VAL:fallback}"
matrix:
  - - "${VAL:fallback}"
    - inner: "${VAL:fallback}"
`),
					},
				}, nil
			},
		}
		c := newSnapshotConfig(src)
		require.NoError(t, c.Load())
		var got map[string]any
		require.NoError(t, c.Scan(&got))
		require.NoError(t, c.Close())

		require.Equal(t, []any{
			"resolved",
			map[string]any{"inner": "resolved"},
		}, got["flat"])
		require.Equal(t, []any{
			[]any{
				"${VAL:fallback}",
				map[string]any{"inner": "${VAL:fallback}"},
			},
		}, got["matrix"])
		require.Zero(t, src.watchCalls.Load())
	})
}

//nolint:paralleltest // mutates process-wide default loggers to verify zero late watcher writes
func TestSnapshotConfigZeroLateWatcherLogWrites(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("label:\n  profile: DEV\n"), 0o600))

	corruptDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(corruptDir, "config.yaml"), []byte("label: [broken\n"), 0o600))

	var slogBuf, stdBuf bytes.Buffer
	prevSlog := slog.Default()
	prevStd := log.Writer()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, nil)))
	log.SetOutput(&stdBuf)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevStd)
	})

	for range 20 {
		_, stage, err := loadGateConfig(dir)
		require.NoError(t, err)
		require.Empty(t, stage)
		require.Empty(t, slogBuf.String())
		require.Empty(t, stdBuf.String())

		_, stage, err = loadGateConfig(corruptDir)
		require.Error(t, err)
		require.Equal(t, stageConfigLoad, stage)
		require.Empty(t, slogBuf.String())
		require.Empty(t, stdBuf.String())
		runtime.Gosched()
	}
}
