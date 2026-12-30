package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/encoding"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

var snapshotPlaceholderRegexp = regexp.MustCompile(`\${(.*?)}`)

// snapshotConfig loads Kratos config sources synchronously once without calling
// Watch, spawning background watcher goroutines, or emitting Kratos logs.
type snapshotConfig struct {
	sources []config.Source
	values  map[string]any
	data    []byte
	loaded  bool
	closed  bool
}

func newSnapshotConfig(sources ...config.Source) *snapshotConfig {
	return &snapshotConfig{sources: sources}
}

func (c *snapshotConfig) Load() error {
	c.values = nil
	c.data = nil
	c.loaded = false
	c.closed = false

	merged := make(map[string]any)
	for _, src := range c.sources {
		if src == nil {
			return errors.New("nil config source")
		}
		kvs, err := src.Load()
		if err != nil {
			return err
		}
		for _, kv := range kvs {
			if kv == nil {
				continue
			}
			next, err := decodeSnapshotKV(kv)
			if err != nil {
				return err
			}
			nextMap, ok := convertSnapshotMap(next).(map[string]any)
			if !ok {
				return fmt.Errorf("config source %q did not decode to an object", kv.Key)
			}
			mergeSnapshotMap(merged, nextMap)
		}
	}
	resolveSnapshotMap(merged, merged)
	c.values = merged
	c.loaded = true
	return nil
}

func (c *snapshotConfig) Scan(v any) error {
	if c.closed {
		return errors.New("config snapshot closed")
	}
	if !c.loaded {
		return errors.New("config snapshot not loaded")
	}
	if c.data == nil {
		data, err := json.Marshal(c.values)
		if err != nil {
			return err
		}
		c.data = data
	}
	if pb, ok := v.(proto.Message); ok {
		return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(c.data, pb)
	}
	return json.Unmarshal(c.data, v)
}

func (c *snapshotConfig) Close() error {
	c.values = nil
	c.data = nil
	c.loaded = false
	c.closed = true
	return nil
}

func decodeSnapshotKV(kv *config.KeyValue) (map[string]any, error) {
	target := make(map[string]any)
	if kv.Format == "" {
		keys := strings.Split(kv.Key, ".")
		cur := target
		for i, k := range keys {
			if i == len(keys)-1 {
				cur[k] = kv.Value
				continue
			}
			sub := make(map[string]any)
			cur[k] = sub
			cur = sub
		}
		return target, nil
	}
	codec := encoding.GetCodec(kv.Format)
	if codec == nil {
		return nil, fmt.Errorf("unsupported key: %s format: %s", kv.Key, kv.Format)
	}
	if err := codec.Unmarshal(kv.Value, &target); err != nil {
		return nil, err
	}
	return target, nil
}

func convertSnapshotMap(src any) any {
	switch m := src.(type) {
	case map[string]any:
		dst := make(map[string]any, len(m))
		for k, v := range m {
			dst[k] = convertSnapshotMap(v)
		}
		return dst
	case map[any]any:
		dst := make(map[string]any, len(m))
		for k, v := range m {
			dst[fmt.Sprint(k)] = convertSnapshotMap(v)
		}
		return dst
	case []any:
		dst := make([]any, len(m))
		for i, v := range m {
			dst[i] = convertSnapshotMap(v)
		}
		return dst
	case []byte:
		return string(m)
	default:
		return src
	}
}

func mergeSnapshotMap(dst, src map[string]any) {
	for key, srcVal := range src {
		if srcMap, ok := srcVal.(map[string]any); ok {
			if dstMap, ok := dst[key].(map[string]any); ok {
				mergeSnapshotMap(dstMap, srcMap)
				continue
			}
		}
		dst[key] = cloneSnapshotValue(srcVal)
	}
}

func cloneSnapshotValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		cloned := make(map[string]any, len(val))
		mergeSnapshotMap(cloned, val)
		return cloned
	case []any:
		cloned := make([]any, len(val))
		for i, item := range val {
			cloned[i] = cloneSnapshotValue(item)
		}
		return cloned
	default:
		return val
	}
}

func resolveSnapshotMap(sub, root map[string]any) {
	for k, v := range sub {
		switch vt := v.(type) {
		case string:
			sub[k] = expandSnapshotString(vt, root)
		case map[string]any:
			resolveSnapshotMap(vt, root)
		case []any:
			resolveSnapshotSlice(vt, root)
		}
	}
}

func resolveSnapshotSlice(items []any, root map[string]any) {
	for i, item := range items {
		switch it := item.(type) {
		case string:
			items[i] = expandSnapshotString(it, root)
		case map[string]any:
			resolveSnapshotMap(it, root)
		case []any:
			resolveSnapshotSlice(it, root)
		}
	}
}

func expandSnapshotString(s string, root map[string]any) string {
	matches := snapshotPlaceholderRegexp.FindAllStringSubmatch(s, -1)
	for _, match := range matches {
		if len(match) != 2 {
			continue
		}
		s = strings.ReplaceAll(s, match[0], lookupSnapshotPlaceholder(root, match[1]))
	}
	return s
}

func lookupSnapshotPlaceholder(root map[string]any, expr string) string {
	args := strings.SplitN(strings.TrimSpace(expr), ":", 2)
	if val, ok := readSnapshotValue(root, args[0]); ok {
		if s, ok := formatSnapshotScalar(val); ok {
			return s
		}
		return ""
	}
	if len(args) > 1 {
		return args[1]
	}
	return ""
}

func readSnapshotValue(values map[string]any, path string) (any, bool) {
	next := values
	keys := strings.Split(path, ".")
	last := len(keys) - 1
	for idx, key := range keys {
		val, ok := next[key]
		if !ok {
			return nil, false
		}
		if idx == last {
			return val, true
		}
		sub, ok := val.(map[string]any)
		if !ok {
			return nil, false
		}
		next = sub
	}
	return nil, false
}

func formatSnapshotScalar(v any) (string, bool) {
	switch val := v.(type) {
	case string:
		return val, true
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return fmt.Sprint(val), true
	case []byte:
		return string(val), true
	case fmt.Stringer:
		return val.String(), true
	default:
		return "", false
	}
}
