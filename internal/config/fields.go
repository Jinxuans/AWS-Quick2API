package config

import (
	"fmt"
	"math"
	"os"
	"reflect"
	"strconv"
	"strings"
)

// envOverride is an environment variable that overrides a config key.
type envOverride struct {
	key, env string
	// apply sets the field from the variable's value and reports whether it
	// did; an unrecognised value leaves the file's setting in force.
	apply func(c *Config, v string) bool
}

var envOverrides = []envOverride{
	{"listen_addrs", "QUICK2API_LISTEN", func(c *Config, v string) bool { c.ListenAddrs = splitCSV(v); return true }},
	{"api_keys", "QUICK2API_API_KEYS", func(c *Config, v string) bool { c.APIKeys = splitCSV(v); return true }},
	{"admin_api_keys", "QUICK2API_ADMIN_API_KEYS", func(c *Config, v string) bool { c.AdminAPIKeys = splitCSV(v); return true }},
	{"admin_password", "QUICK2API_ADMIN_PASSWORD", func(c *Config, v string) bool { c.AdminPassword = v; return true }},
	{"data_dir", "QUICK2API_DATA_DIR", func(c *Config, v string) bool { c.DataDir = v; return true }},
	{"tls_cert_file", "QUICK2API_TLS_CERT_FILE", func(c *Config, v string) bool { c.TLSCertFile = v; return true }},
	{"tls_key_file", "QUICK2API_TLS_KEY_FILE", func(c *Config, v string) bool { c.TLSKeyFile = v; return true }},
	{"trusted_proxies", "QUICK2API_TRUSTED_PROXIES", func(c *Config, v string) bool { c.TrustedProxies = splitCSV(v); return true }},
	{"proxy_url", "QUICK2API_PROXY_URL", func(c *Config, v string) bool { c.ProxyURL = v; return true }},
	{"debug", "QUICK2API_DEBUG", func(c *Config, v string) bool {
		if strings.EqualFold(v, "true") || v == "1" {
			c.Debug = true
			return true
		}
		return false
	}},
	{"seamless_update", "QUICK2API_SEAMLESS_UPDATE", func(c *Config, v string) bool {
		switch {
		case strings.EqualFold(v, "true") || v == "1":
			c.SeamlessUpdate = true
		case strings.EqualFold(v, "false") || v == "0":
			c.SeamlessUpdate = false
		default:
			return false
		}
		return true
	}},
	{"request_log_content", "QUICK2API_REQUEST_LOG_CONTENT", func(c *Config, v string) bool { c.RequestLogContent = v; return true }},
	{"request_history_days", "QUICK2API_REQUEST_HISTORY_DAYS", func(c *Config, v string) bool {
		n, err := strconv.Atoi(v)
		if err != nil {
			return false
		}
		c.RequestHistoryDays = n
		return true
	}},
}

// EnvLocked maps each config key an environment variable overrides to that
// variable: editing such a key in config.yaml changes nothing.
func EnvLocked() map[string]string {
	locked := map[string]string{}
	var scratch Config
	for _, o := range envOverrides {
		if v := strings.TrimSpace(os.Getenv(o.env)); v != "" && o.apply(&scratch, v) {
			locked[o.key] = o.env
		}
	}
	return locked
}

// Field is one config.yaml key: Kind is "int", "bool", "string" or "list".
type Field struct {
	Key   string
	Kind  string
	index int
}

var fields = func() []Field {
	t := reflect.TypeOf(Config{})
	out := make([]Field, 0, t.NumField())
	for i := range t.NumField() {
		f := t.Field(i)
		key := strings.Split(f.Tag.Get("yaml"), ",")[0]
		// model_routes is a []models.Route, not a scalar or []string: it is
		// edited through its own endpoint (config_admin.go), never through
		// this reflection-based field editor, so it is not one of these Fields.
		if key == "" || key == "-" || key == "model_routes" {
			continue
		}
		kind := ""
		switch f.Type.Kind() {
		case reflect.Int:
			kind = "int"
		case reflect.Bool:
			kind = "bool"
		case reflect.String:
			kind = "string"
		case reflect.Slice:
			kind = "list"
		}
		if kind == "" {
			panic("config: unsupported field type for " + key)
		}
		out = append(out, Field{Key: key, Kind: kind, index: i})
	}
	return out
}()

// Fields lists the config keys in declaration order.
func Fields() []Field { return append([]Field(nil), fields...) }

// LookupField finds a config key.
func LookupField(key string) (Field, bool) {
	for _, f := range fields {
		if f.Key == key {
			return f, true
		}
	}
	return Field{}, false
}

// Get returns the key's value as int, bool, string or []string.
func (c Config) Get(key string) any {
	f, ok := LookupField(key)
	if !ok {
		return nil
	}
	v := reflect.ValueOf(c).Field(f.index)
	if v.Kind() == reflect.Slice {
		return append([]string{}, v.Interface().([]string)...)
	}
	return v.Interface()
}

// CopyField sets dst's key to src's value.
func CopyField(dst *Config, src Config, key string) {
	if f, ok := LookupField(key); ok {
		reflect.ValueOf(dst).Elem().Field(f.index).Set(reflect.ValueOf(src).Field(f.index))
	}
}

// ChangedFields lists the keys whose values differ between a and b.
func ChangedFields(a, b Config) []string {
	var changed []string
	for _, f := range fields {
		if !reflect.DeepEqual(a.Get(f.Key), b.Get(f.Key)) {
			changed = append(changed, f.Key)
		}
	}
	return changed
}

// Coerce converts a JSON-decoded value to the key's kind for SetFields.
func (f Field) Coerce(v any) (any, error) {
	switch f.Kind {
	case "int":
		n, ok := v.(float64)
		if !ok || n != math.Trunc(n) || math.Abs(n) > math.MaxInt32 {
			return nil, fmt.Errorf("%s must be an integer", f.Key)
		}
		return int(n), nil
	case "bool":
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("%s must be true or false", f.Key)
		}
		return b, nil
	case "string":
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%s must be a string", f.Key)
		}
		return strings.TrimSpace(s), nil
	case "list":
		items, ok := v.([]any)
		if !ok {
			return nil, fmt.Errorf("%s must be a list of strings", f.Key)
		}
		out := make([]string, 0, len(items))
		for _, item := range items {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s must be a list of strings", f.Key)
			}
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("%s cannot be set", f.Key)
}

// ContentWarning is the warning logged while conversation text is recorded;
// "" when content logging is off.
func (c Config) ContentWarning() string {
	mode := c.ContentLogMode()
	if mode == ContentOff {
		return ""
	}
	scope := "every request"
	if mode == ContentErrors {
		scope = "failed requests"
	}
	days := ContentRetentionDays
	if c.LogRetentionDays > 0 && c.LogRetentionDays < days {
		days = c.LogRetentionDays
	}
	kept := fmt.Sprintf("%d days after their last write", days)
	return fmt.Sprintf("request_log_content=%s: conversation text (prompts, replies, tool arguments and results) and the images and files of %s are written verbatim, without truncation or redaction, to %s/sessions/*.content.jsonl and %s/media, and kept %s. Only a signed-in admin can read them in the console.",
		mode, scope, c.RequestLogDir, c.RequestLogDir, kept)
}
