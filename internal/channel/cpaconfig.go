package channel

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// metaDefaultBaseURL is where CPA sends a meta-api-key entry without a
// base-url; the entry's auth_index is derived with it.
const metaDefaultBaseURL = "https://api.meta.ai/v1"

// cpaDocument holds the credential lists of CPA's config.yaml in both
// layouts, the global proxy-url (requests.proxy-url in v8, top-level before)
// and force-model-prefix. Each list is a pointer so that a present but empty
// list differs from an absent one.
type cpaDocument struct {
	ProxyURL         string `yaml:"proxy-url"`
	ForceModelPrefix bool   `yaml:"force-model-prefix"`
	Requests         struct {
		ProxyURL *string `yaml:"proxy-url"`
	} `yaml:"requests"`
	Grouped      cpaGroupedKeys `yaml:"api-keys"`
	Gemini       *[]cpaEntry    `yaml:"gemini-api-key"`
	Interactions *[]cpaEntry    `yaml:"interactions-api-key"`
	Codex        *[]cpaEntry    `yaml:"codex-api-key"`
	Claude       *[]cpaEntry    `yaml:"claude-api-key"`
	XAI          *[]cpaEntry    `yaml:"xai-api-key"`
	Meta         *[]cpaEntry    `yaml:"meta-api-key"`
	Compat       *[]cpaEntry    `yaml:"openai-compatibility"`
}

// cpaGroupedKeys is the v8 api-keys mapping of families to groups. In the
// older layout api-keys is the list of client keys, which decodes to
// nothing here. vertex is absent: CPA derives its indexes from internal
// credential IDs, not from base URL and key.
type cpaGroupedKeys struct {
	Gemini       *[]cpaEntry `yaml:"gemini"`
	Interactions *[]cpaEntry `yaml:"interactions"`
	Codex        *[]cpaEntry `yaml:"codex"`
	Claude       *[]cpaEntry `yaml:"claude"`
	XAI          *[]cpaEntry `yaml:"xai"`
	Meta         *[]cpaEntry `yaml:"meta"`
	Compat       *[]cpaEntry `yaml:"openai-compatibility"`
}

func (g *cpaGroupedKeys) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return nil
	}
	type plain cpaGroupedKeys
	return node.Decode((*plain)(g))
}

// cpaEntry decodes the fields that matter in every credential layout: an
// older entry (api-key, base-url, proxy-url, prefix, headers,
// excluded-models and connection-pool), a v8 group (name, base-url, keys and
// the proxy-url, prefix, headers, excluded-models and connection-pool its
// keys share) and an openai-compatibility provider (name, disabled,
// connection-pool, plus api-key-entries in the older layout or keys in v8).
type cpaEntry struct {
	Name           string            `yaml:"name"`
	APIKey         string            `yaml:"api-key"`
	BaseURL        string            `yaml:"base-url"`
	ProxyURL       string            `yaml:"proxy-url"`
	Prefix         string            `yaml:"prefix"`
	Headers        map[string]string `yaml:"headers"`
	ExcludedModels []string          `yaml:"excluded-models"`
	Models         []cpaModel        `yaml:"models"`
	ConnectionPool *cpaPool          `yaml:"connection-pool"`
	Disabled       bool              `yaml:"disabled"`
	Keys           []cpaKey          `yaml:"keys"`
	APIKeyEntries  []cpaKey          `yaml:"api-key-entries"`
}

// cpaPool is a connection-pool block. CPA appends the block a credential
// ends up with, even an empty one, to the seeds of its auth_index and ID, so
// pooling a key or changing how gives it new ones. A field is nil when the
// block leaves it out or sets it to null.
type cpaPool struct {
	Enabled             *bool   `yaml:"enabled"`
	IdleConnTimeout     *string `yaml:"idle-conn-timeout"`
	MaxIdleConnsPerHost *int    `yaml:"max-idle-conns-per-host"`
}

// withKey is the block a key of a v8 group ends up with: CPA merges the
// key's block onto the group's field by field before decoding, so every field
// the key sets, an empty string included, replaces the group's.
func (group *cpaPool) withKey(key *cpaPool) *cpaPool {
	if key == nil {
		return group
	}
	if group == nil {
		return key
	}
	merged := *group
	if key.Enabled != nil {
		merged.Enabled = key.Enabled
	}
	if key.IdleConnTimeout != nil {
		merged.IdleConnTimeout = key.IdleConnTimeout
	}
	if key.MaxIdleConnsPerHost != nil {
		merged.MaxIdleConnsPerHost = key.MaxIdleConnsPerHost
	}
	return &merged
}

// forCompatKey is the block a key of an openai-compatibility provider ends up
// with: CPA resolves it on the decoded config, where an idle-conn-timeout
// left blank inherits like an unset field.
func (provider *cpaPool) forCompatKey(key *cpaPool) *cpaPool {
	if key == nil {
		return provider
	}
	if provider == nil {
		return key
	}
	merged := *key
	if merged.Enabled == nil {
		merged.Enabled = provider.Enabled
	}
	if merged.IdleConnTimeout == nil || strings.TrimSpace(*merged.IdleConnTimeout) == "" {
		merged.IdleConnTimeout = provider.IdleConnTimeout
	}
	if merged.MaxIdleConnsPerHost == nil {
		merged.MaxIdleConnsPerHost = provider.MaxIdleConnsPerHost
	}
	return &merged
}

// seed is the block's part of an auth_index or ID seed as CPA writes it,
// "" without a block.
func (p *cpaPool) seed() string {
	if p == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("pool:")
	if p.Enabled != nil {
		b.WriteString(strconv.FormatBool(*p.Enabled))
	}
	b.WriteByte(0)
	if p.IdleConnTimeout != nil {
		b.WriteString(strings.TrimSpace(*p.IdleConnTimeout))
	}
	b.WriteByte(0)
	if p.MaxIdleConnsPerHost != nil {
		b.WriteString(strconv.Itoa(*p.MaxIdleConnsPerHost))
	}
	return b.String()
}

// cpaModel is one models entry: the upstream name and the name clients use
// for it, which CPA's config keeps under the host's own field name.
type cpaModel struct {
	Name       string `yaml:"name"`
	ClientName string `yaml:"alias"`
}

// cpaKey is one key of a v8 group or an openai-compatibility provider. In a
// v8 group a field the key sets, other than null, replaces the group's.
type cpaKey struct {
	APIKey         string            `yaml:"api-key"`
	ProxyURL       *string           `yaml:"proxy-url"`
	Prefix         *string           `yaml:"prefix"`
	Headers        map[string]string `yaml:"headers"`
	ExcludedModels *[]string         `yaml:"excluded-models"`
	Models         *[]cpaModel       `yaml:"models"`
	ConnectionPool *cpaPool          `yaml:"connection-pool"`
}

// configKey is one credential CPA builds from an entry, with the proxy-url,
// prefix, headers, excluded-models, models and connection-pool in effect for
// it.
type configKey struct {
	apiKey, proxyURL, prefix string
	headers                  map[string]string
	excludedModels           []string
	models                   []cpaModel
	pool                     *cpaPool
}

// configKeyDisabled is the excluded-models entry with which CPA's panel
// disables a config API key: CPA keeps the credential but registers no
// model for it, so nothing is routed to it, not even a request pinned to
// its ID.
const configKeyDisabled = "*"

// ReadCPAConfig parses CPA's config.yaml (the v8 layout api-keys.<kind>[] and
// the older top-level <kind>-api-key and openai-compatibility lists) and
// returns the credentials keyed by auth_index; of several with one
// auth_index the first is kept.
//
// It mirrors how CPA builds credentials: a family present under the v8
// api-keys mapping replaces the older list of the same family; a v8 group's
// base-url, proxy-url, prefix and headers apply to each of its keys, and its
// connection-pool is merged with each key's; entries
// without a key are skipped, as are codex and xai entries without a
// base-url, meta keys starting with "dca:" and disabled or base-url-less
// openai-compatibility providers; a meta entry without a base-url uses
// https://api.meta.ai/v1. A key without its own proxy-url gets the global
// one; as in CPA, a requests.proxy-url replaces the older top-level key. A
// key outside openai-compatibility whose excluded-models holds "*" is kept
// and marked Disabled.
// Values of an unexpected type are skipped. No error returned here quotes a
// key.
func ReadCPAConfig(path string) (map[string]Credential, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read CPA config: %w", err)
	}
	var doc cpaDocument
	if err := yaml.Unmarshal(raw, &doc); err != nil && !isTypeError(err) {
		return nil, fmt.Errorf("parse CPA config %s: %w", path, err)
	}
	globalProxy := strings.TrimSpace(doc.ProxyURL)
	if doc.Requests.ProxyURL != nil {
		globalProxy = strings.TrimSpace(*doc.Requests.ProxyURL)
	}
	grouped := &doc.Grouped
	families := []struct {
		// kind names the family under api-keys; prefix is its older
		// top-level key and its auth_index seed prefix.
		kind, prefix    string
		grouped, listed *[]cpaEntry
	}{
		{"gemini", "gemini-api-key", grouped.Gemini, doc.Gemini},
		{"interactions", "interactions-api-key", grouped.Interactions, doc.Interactions},
		{"codex", "codex-api-key", grouped.Codex, doc.Codex},
		{"claude", "claude-api-key", grouped.Claude, doc.Claude},
		{"xai", "xai-api-key", grouped.XAI, doc.XAI},
		{"meta", "meta-api-key", grouped.Meta, doc.Meta},
		{"openai-compatibility", "openai-compatibility", grouped.Compat, doc.Compat},
	}
	credentials := make(map[string]Credential)
	for _, family := range families {
		entries, v8 := family.listed, false
		if family.grouped != nil {
			entries, v8 = family.grouped, true
		}
		if entries == nil {
			continue
		}
		for _, entry := range *entries {
			for _, key := range familyKeys(family.kind, v8, entry) {
				addCredential(credentials, family.kind, family.prefix, entry, key, globalProxy, doc.ForceModelPrefix)
			}
		}
	}
	return credentials, nil
}

// familyKeys lists the credentials an entry contributes under the entry's
// base-url.
func familyKeys(kind string, v8 bool, entry cpaEntry) []configKey {
	if kind == "openai-compatibility" {
		if entry.Disabled || strings.TrimSpace(entry.BaseURL) == "" {
			return nil
		}
		keys := entry.APIKeyEntries
		if v8 {
			keys = entry.Keys
		}
		// Only a key entry's own proxy-url is part of its ID.
		out := make([]configKey, 0, len(keys))
		for _, key := range keys {
			c := configKey{apiKey: key.APIKey, pool: entry.ConnectionPool.forCompatKey(key.ConnectionPool)}
			if key.ProxyURL != nil {
				c.proxyURL = *key.ProxyURL
			}
			out = append(out, c)
		}
		return out
	}
	shared := configKey{apiKey: entry.APIKey, proxyURL: entry.ProxyURL, prefix: entry.Prefix, headers: entry.Headers, excludedModels: entry.ExcludedModels, models: entry.Models, pool: entry.ConnectionPool}
	if !v8 {
		return []configKey{shared}
	}
	out := make([]configKey, 0, len(entry.Keys))
	for _, key := range entry.Keys {
		c := shared
		c.apiKey = key.APIKey
		c.pool = entry.ConnectionPool.withKey(key.ConnectionPool)
		if key.ProxyURL != nil {
			c.proxyURL = *key.ProxyURL
		}
		if key.Prefix != nil {
			c.prefix = *key.Prefix
		}
		if key.Headers != nil {
			c.headers = key.Headers
		}
		if key.ExcludedModels != nil {
			c.excludedModels = *key.ExcludedModels
		}
		if key.Models != nil {
			c.models = *key.Models
		}
		out = append(out, c)
	}
	return out
}

func addCredential(credentials map[string]Credential, kind, prefix string, entry cpaEntry, c configKey, globalProxy string, forceModelPrefix bool) {
	key, base := strings.TrimSpace(c.apiKey), strings.TrimSpace(entry.BaseURL)
	switch kind {
	case "codex", "xai":
		if base == "" {
			return
		}
	case "meta":
		if strings.HasPrefix(key, "dca:") {
			return
		}
		if base == "" {
			base = metaDefaultBaseURL
		}
	}
	if key == "" {
		return
	}
	index := authIndexFor(prefix, base, key, c.pool)
	if _, exists := credentials[index]; exists {
		return
	}
	withPool := func(parts ...string) []string {
		if seed := c.pool.seed(); seed != "" {
			return append(parts, seed)
		}
		return parts
	}
	credential := Credential{AuthIndex: index, Kind: kind, Group: strings.TrimSpace(entry.Name), BaseURL: base, APIKey: key, ProxyURL: strings.TrimSpace(c.proxyURL)}
	if credential.ProxyURL == "" {
		credential.ProxyURL = globalProxy
	}
	if kind == "openai-compatibility" {
		name := strings.ToLower(credential.Group)
		if name == "" {
			name = "openai-compatibility"
		}
		credential.Provider = compatProviderKey(name)
		credential.ID = authIDFor("openai-compatibility:"+name, withPool(key, base, c.proxyURL)...)
	} else {
		credential.Provider = kind
		if kind == "interactions" {
			credential.Provider = "gemini-interactions"
		}
		credential.ID = authIDFor(credential.Provider+":apikey", withPool(key, base, c.proxyURL, modelPrefix(c.prefix), sortedHeaders(c.headers))...)
		for _, model := range c.excludedModels {
			if model = strings.TrimSpace(model); model != "" {
				credential.ExcludedModels = append(credential.ExcludedModels, model)
			}
		}
		credential.Disabled = slices.Contains(credential.ExcludedModels, configKeyDisabled)
		credential.Models = servedModels(c.models, c.excludedModels, modelPrefix(c.prefix), forceModelPrefix)
	}
	credentials[index] = credential
}

// servedModels lists the names clients ask a key for: each entry's client
// name, else its name, less those an excluded-models pattern matches. A key
// with a prefix also serves prefix/name, and under force-model-prefix only
// that, unless the prefix is the name itself. nil means the key lists no
// models.
func servedModels(models []cpaModel, excluded []string, prefix string, forceModelPrefix bool) []string {
	if len(models) == 0 {
		return nil
	}
	out := []string{}
	add := func(name string) {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for _, m := range models {
		name := strings.TrimSpace(m.ClientName)
		if name == "" {
			name = strings.TrimSpace(m.Name)
		}
		if name == "" || slices.ContainsFunc(excluded, func(pattern string) bool { return modelExcluded(pattern, name) }) {
			continue
		}
		if prefix == "" || !forceModelPrefix || prefix == name {
			add(name)
		}
		if prefix != "" {
			add(prefix + "/" + name)
		}
	}
	return out
}

// modelExcluded matches an excluded-models pattern as CPA does: without case,
// "*" standing for any run of characters (slashes included) and every other
// character for itself.
func modelExcluded(pattern, model string) bool {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	if pattern == "" {
		return false
	}
	value := strings.ToLower(strings.TrimSpace(model))
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == value
	}
	head, tail := parts[0], parts[len(parts)-1]
	if !strings.HasPrefix(value, head) {
		return false
	}
	value = value[len(head):]
	if !strings.HasSuffix(value, tail) {
		return false
	}
	value = value[:len(value)-len(tail)]
	for _, segment := range parts[1 : len(parts)-1] {
		i := strings.Index(value, segment)
		if i < 0 {
			return false
		}
		value = value[i+len(segment):]
	}
	return true
}

// authIDFor is the ID CPA's config synthesizer gives a credential: kind, ":"
// and the first 12 hex characters of sha256 over kind and each trimmed part
// behind a NUL byte. CPA appends "-1", "-2"… to an ID it has given already,
// but such a repeat has the auth_index of an earlier entry, of which the
// first is the one kept.
func authIDFor(kind string, parts ...string) string {
	hash := sha256.New()
	hash.Write([]byte(kind))
	for _, part := range parts {
		hash.Write([]byte{0})
		hash.Write([]byte(strings.TrimSpace(part)))
	}
	return kind + ":" + hex.EncodeToString(hash.Sum(nil))[:12]
}

// modelPrefix normalizes a prefix as CPA does before building the ID: outer
// slashes go, and one with a slash left inside counts as none.
func modelPrefix(prefix string) string {
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if strings.Contains(prefix, "/") {
		return ""
	}
	return prefix
}

// sortedHeaders is the headers part of an ID: the pairs with a non-empty
// trimmed name and value, sorted by name, each as name NUL value NUL.
func sortedHeaders(headers map[string]string) string {
	clean := make(map[string]string, len(headers))
	for name, value := range headers {
		if name, value = strings.TrimSpace(name), strings.TrimSpace(value); name != "" && value != "" {
			clean[name] = value
		}
	}
	names := slices.Sorted(maps.Keys(clean))
	var b strings.Builder
	for _, name := range names {
		b.WriteString(name)
		b.WriteByte(0)
		b.WriteString(clean[name])
		b.WriteByte(0)
	}
	return b.String()
}

// compatProviderKey is the provider CPA files an openai-compatibility
// provider under, from its lowercased name.
func compatProviderKey(name string) string {
	if name == "openai-compatibility" || strings.HasPrefix(name, "openai-compatible-") {
		return name
	}
	return "openai-compatible-" + name
}

// authIndexFor is CPA's auth_index for a config credential: the first 8
// bytes of sha256 over "<prefix>:" + base_url + "+" + api_key, followed by
// a NUL and the connection-pool seed when the credential has a block, in
// hex.
func authIndexFor(prefix, baseURL, apiKey string, pool *cpaPool) string {
	seed := prefix + ":" + baseURL + "+" + apiKey
	if poolSeed := pool.seed(); poolSeed != "" {
		seed += "\x00" + poolSeed
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(seed)))
	return hex.EncodeToString(sum[:8])
}

// isTypeError reports a value-type mismatch. Decoding then continues with
// the other values; the error text quotes the start of the offending value,
// which may be a key, so it is never passed on.
func isTypeError(err error) bool {
	var typeErr *yaml.TypeError
	return errors.As(err, &typeErr)
}
