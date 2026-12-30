package main

import (
	"bytes"
	"errors"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
	"github.com/go-kratos/kratos/v3/config/file"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/server"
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

//nolint:paralleltest // mutates process-wide env and default loggers to verify silent config_load rejection
func TestSnapshotConfigNullPlaceholderRejectionAndContrasts(t *testing.T) {
	clearGateStartupEnv(t)

	var slogBuf, stdBuf bytes.Buffer
	prevSlog := slog.Default()
	prevStd := log.Writer()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, nil)))
	log.SetOutput(&stdBuf)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevStd)
	})

	const (
		envSentinel      = "ENV_REDIS_SENTINEL_9988"
		fallbackSentinel = "FALLBACK_REDIS_SENTINEL_7766"
	)

	rejectCases := []struct {
		name string
		env  map[string]string
		yaml string
	}{
		{
			name: "top-level null with default",
			yaml: "REDIS_PASSWORD: null\ndata:\n  redis:\n    password: \"${REDIS_PASSWORD:" + fallbackSentinel + "}\"\n",
		},
		{
			name: "top-level null without default",
			yaml: "REDIS_PASSWORD: null\ndata:\n  redis:\n    password: \"${REDIS_PASSWORD}\"\n",
		},
		{
			name: "top-level null overriding env value",
			env:  map[string]string{"PANTHEON_REDIS_PASSWORD": envSentinel},
			yaml: "REDIS_PASSWORD: null\ndata:\n  redis:\n    password: \"${REDIS_PASSWORD:" + fallbackSentinel + "}\"\n",
		},
		{
			name: "nested null with default",
			yaml: "nested:\n  password: null\ndata:\n  redis:\n    password: \"${nested.password:" + fallbackSentinel + "}\"\n",
		},
		{
			name: "nested null without default",
			yaml: "nested:\n  password: null\ndata:\n  redis:\n    password: \"${nested.password}\"\n",
		},
		{
			name: "sequence string element referencing null",
			yaml: "ETCD_ADDR: null\netcd:\n  endpoints:\n    - \"${ETCD_ADDR:127.0.0.1:2379}\"\n",
		},
		{
			name: "sequence map element referencing null",
			yaml: "ITEM_VALUE: null\nitems:\n  - password: \"${ITEM_VALUE:" + fallbackSentinel + "}\"\n",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(tc.yaml), 0o600))

			_, stage, err := loadGateConfig(dir)
			require.ErrorIs(t, err, errSnapshotNullPlaceholder)
			require.Equal(t, stageConfigLoad, stage)
			require.NotContains(t, err.Error(), envSentinel)
			require.NotContains(t, err.Error(), fallbackSentinel)
			require.Empty(t, slogBuf.String())
			require.Empty(t, stdBuf.String())
		})
	}

	// Production startGate path must stop early at config_load before validation, listen, or dependency_init.
	t.Run("startGate stops at config_load on null overriding env", func(t *testing.T) {
		t.Setenv("PANTHEON_REDIS_PASSWORD", envSentinel)
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(`
REDIS_PASSWORD: null
label:
  service: "janus.gate.interface"
  profile: "DEV"
  color: "local"
  language: "en"
trace:
  endpoint: localhost:4318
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
  redis:
    addr: "127.0.0.1:6379"
    password: "${REDIS_PASSWORD:`+fallbackSentinel+`}"
`), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "registry.yaml"), []byte("etcd:\n  endpoints:\n    - 127.0.0.1:2379\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "secret.yaml"), []byte("account_aes_key: k\nserver_cert_private_key: p\nclient_cert: c\n"), 0o600))

		listenCalls := 0
		deps := startupDeps{
			loadConfig:   loadGateConfig,
			initSecurity: func(*conf.Secret) error { t.Fatal("initSecurity must not run"); return nil },
			initTrace:    func(string, string, string, string) error { t.Fatal("initTrace must not run"); return nil },
			initXLog:     func(string, string, string, string, string, string, string) *slog.Logger { return slog.Default() },
			listen: func(*admission.Gate) (io.Closer, error) {
				listenCalls++
				t.Fatal("listen must not run on config_load failure")
				return nil, nil
			},
			buildApp: func(*conf.Server, *conf.Label, *conf.Registry, *conf.Data, *slog.Logger, *health.Server, *admission.Gate, *server.Deployment) (*kratos.App, func(), error) {
				t.Fatal("buildApp must not run on config_load failure")
				return nil, nil, nil
			},
		}

		_, stage, err := startGate([]string{"-conf", dir}, deps)
		require.ErrorIs(t, err, errSnapshotNullPlaceholder)
		require.Equal(t, stageConfigLoad, stage)
		require.Zero(t, listenCalls)
		require.NotContains(t, err.Error(), envSentinel)
		require.NotContains(t, err.Error(), fallbackSentinel)
		require.Empty(t, slogBuf.String())
		require.Empty(t, stdBuf.String())
	})

	// Contrast cases: unreferenced null, missing keys, explicit empty strings, valid values,
	// sequences, and non-recursive nested sequences continue to work as before.
	t.Run("unreferenced null missing empty valid and nested sequence succeed", func(t *testing.T) {
		t.Setenv("PANTHEON_EMPTY_ENV", "")
		t.Setenv("PANTHEON_VALID_ENV", "from-env")

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(`
UNUSED_NULL: null
nested_unused:
  val: null
EMPTY_YAML: ""
VALID_YAML: "from-yaml"
NULL_FOR_NESTED_LIST: null
resolved:
  missing_with_default: "${MISSING_KEY:fallback-val}"
  missing_no_default: "${MISSING_NO_DEFAULT}"
  empty_yaml_with_default: "${EMPTY_YAML:should-not-use}"
  empty_yaml_no_default: "${EMPTY_YAML}"
  empty_env_with_default: "${EMPTY_ENV:should-not-use}"
  valid_env: "${VALID_ENV:fallback}"
  valid_yaml: "${VALID_YAML:fallback}"
  seq:
    - "${VALID_ENV:fallback}"
    - "${MISSING_SEQ:seq-default}"
    - "${EMPTY_YAML:unused}"
    - item: "${VALID_YAML:fallback}"
  nested_seq:
    - - "${NULL_FOR_NESTED_LIST:kept-literal}"
`), 0o600))

		c := newSnapshotConfig(
			env.NewSource(profile.OrgPrefix),
			file.NewSource(dir),
		)
		require.NoError(t, c.Load())
		var raw map[string]any
		require.NoError(t, c.Scan(&raw))
		require.NoError(t, c.Close())

		resolved, ok := raw["resolved"].(map[string]any)
		require.True(t, ok)
		require.Equal(t, "fallback-val", resolved["missing_with_default"])
		require.Empty(t, resolved["missing_no_default"])
		require.Empty(t, resolved["empty_yaml_with_default"])
		require.Empty(t, resolved["empty_yaml_no_default"])
		require.Empty(t, resolved["empty_env_with_default"])
		require.Equal(t, "from-env", resolved["valid_env"])
		require.Equal(t, "from-yaml", resolved["valid_yaml"])
		require.Equal(t, []any{
			"from-env",
			"seq-default",
			"",
			map[string]any{"item": "from-yaml"},
		}, resolved["seq"])
		require.Equal(t, []any{
			[]any{"${NULL_FOR_NESTED_LIST:kept-literal}"},
		}, resolved["nested_seq"])
		require.Empty(t, slogBuf.String())
		require.Empty(t, stdBuf.String())
	})

	// Loggers must be restored after silent rejection and contrast checks.
	slog.Info("post-null-check-slog")
	log.Print("post-null-check-stdlog")
	require.Contains(t, slogBuf.String(), "post-null-check-slog")
	require.Contains(t, stdBuf.String(), "post-null-check-stdlog")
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
