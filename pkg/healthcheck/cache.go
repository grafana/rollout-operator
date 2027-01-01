package healthcheck

import (
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// cachedConfig preserves invalid policies separately from absent policies.
// UID and generation apply to both valid and invalid entries.
type cachedConfig struct {
	config     *Config
	uid        string
	generation int64
	err        error
}

// configCache holds policies for one namespace, keyed by name.
type configCache struct {
	entries map[string]cachedConfig
	lock    sync.RWMutex
}

func newConfigCache() *configCache { return &configCache{entries: map[string]cachedConfig{}} }
func (c *configCache) addOrUpdateRaw(obj *unstructured.Unstructured) (bool, int64, error) {
	cfg, err := Parse(obj)
	updated, generation := c.store(obj.GetName(), cachedConfig{config: cfg, uid: string(obj.GetUID()), generation: obj.GetGeneration(), err: err})
	return updated, generation, err
}
func (c *configCache) addOrUpdate(cfg *Config) (bool, int64) {
	return c.store(cfg.Name, cachedConfig{config: cfg, uid: cfg.UID, generation: cfg.Generation})
}
func (c *configCache) store(name string, entry cachedConfig) (bool, int64) {
	c.lock.Lock()
	defer c.lock.Unlock()
	old, found := c.entries[name]
	if found && old.uid == entry.uid && old.generation >= entry.generation {
		return false, old.generation
	}
	c.entries[name] = entry
	return true, entry.generation
}
func (c *configCache) delete(uid string, generation int64, name string) (bool, int64) {
	c.lock.Lock()
	defer c.lock.Unlock()
	old, found := c.entries[name]
	if !found {
		return false, -1
	}
	if old.uid != uid || old.generation > generation {
		return false, old.generation
	}
	delete(c.entries, name)
	return true, old.generation
}

// Lookup returns (nil, nil) only when the policy is absent. An invalid policy
// returns its decoding or construction error so the gate can pause instead of bypassing it.
func (c *configCache) Lookup(name string) (*Config, error) {
	c.lock.RLock()
	defer c.lock.RUnlock()
	entry := c.entries[name]
	return entry.config, entry.err
}
