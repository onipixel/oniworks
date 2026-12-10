// Package app provides the IoC service container and application bootstrap.
package app

import (
	"fmt"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// BindingFunc is a factory function that receives the container and returns a service.
type BindingFunc func(c *Container) (any, error)

// Container is the IoC service container. It manages bindings, singletons, and instances.
type Container struct {
	mu         sync.RWMutex
	bindings   map[string]BindingFunc
	singletons map[string]bool
	instances  map[string]any
	building   map[string]*sync.Mutex // per-singleton first-build lock
	aliases    map[string]string
	tags       map[string][]string

	// resolving tracks per-goroutine in-progress resolutions so a circular
	// dependency (a factory that directly or indirectly Makes itself) is
	// reported as a clear error instead of a stack overflow.
	resolvingMu sync.Mutex
	resolving   map[uint64][]string
}

// NewContainer creates a new empty Container.
func NewContainer() *Container {
	return &Container{
		bindings:   make(map[string]BindingFunc),
		singletons: make(map[string]bool),
		instances:  make(map[string]any),
		building:   make(map[string]*sync.Mutex),
		aliases:    make(map[string]string),
		tags:       make(map[string][]string),
		resolving:  make(map[uint64][]string),
	}
}

// Bind registers a transient binding. A new instance is created each time Make is called.
// Re-binding an abstract evicts any previously cached singleton instance.
func (c *Container) Bind(abstract string, factory BindingFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bindings[abstract] = factory
	c.singletons[abstract] = false
	delete(c.instances, abstract) // evict stale resolved instance
}

// Singleton registers a singleton binding. The same instance is returned on every Make call.
// Re-binding an abstract evicts any previously cached singleton instance so the
// new factory takes effect.
func (c *Container) Singleton(abstract string, factory BindingFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bindings[abstract] = factory
	c.singletons[abstract] = true
	delete(c.instances, abstract) // evict stale resolved instance
}

// Instance registers an already-constructed value as a shared instance.
func (c *Container) Instance(abstract string, instance any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.instances[abstract] = instance
	c.singletons[abstract] = true
}

// Alias registers an alias for an abstract binding.
func (c *Container) Alias(abstract, alias string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.aliases[alias] = abstract
}

// Tag assigns a set of abstracts to a named tag group.
func (c *Container) Tag(abstracts []string, tag string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tags[tag] = append(c.tags[tag], abstracts...)
}

// Tagged returns all services registered under the given tag.
func (c *Container) Tagged(tag string) ([]any, error) {
	c.mu.RLock()
	abstracts, ok := c.tags[tag]
	c.mu.RUnlock()
	if !ok {
		return nil, nil
	}
	var results []any
	for _, abstract := range abstracts {
		svc, err := c.Make(abstract)
		if err != nil {
			return nil, err
		}
		results = append(results, svc)
	}
	return results, nil
}

// Make resolves a service from the container by its abstract name.
func (c *Container) Make(abstract string) (any, error) {
	// Resolve alias
	c.mu.RLock()
	if alias, ok := c.aliases[abstract]; ok {
		abstract = alias
	}
	c.mu.RUnlock()

	// Fast path: return existing singleton instance
	c.mu.RLock()
	if inst, ok := c.instances[abstract]; ok {
		c.mu.RUnlock()
		return inst, nil
	}
	factory, hasFactory := c.bindings[abstract]
	isSingleton := c.singletons[abstract]
	c.mu.RUnlock()

	if !hasFactory {
		return nil, fmt.Errorf("container: no binding registered for %q", abstract)
	}

	// Circular-dependency guard: if this goroutine is already resolving this
	// abstract, the factory graph has a cycle.
	gid := goroutineID()
	c.resolvingMu.Lock()
	stack := c.resolving[gid]
	for _, in := range stack {
		if in == abstract {
			chain := strings.Join(append(stack, abstract), " -> ")
			c.resolvingMu.Unlock()
			return nil, fmt.Errorf("container: circular dependency detected: %s", chain)
		}
	}
	c.resolving[gid] = append(stack, abstract)
	c.resolvingMu.Unlock()
	defer func() {
		c.resolvingMu.Lock()
		stack := c.resolving[gid]
		if len(stack) <= 1 {
			delete(c.resolving, gid)
		} else {
			c.resolving[gid] = stack[:len(stack)-1]
		}
		c.resolvingMu.Unlock()
	}()

	if isSingleton {
		// Serialize first builds so the factory runs once. Taken after the cycle
		// check so a self-referencing factory errors instead of self-deadlocking.
		c.mu.Lock()
		bmu, ok := c.building[abstract]
		if !ok {
			bmu = new(sync.Mutex)
			c.building[abstract] = bmu
		}
		c.mu.Unlock()
		bmu.Lock()
		defer bmu.Unlock()
		c.mu.RLock()
		inst, ok := c.instances[abstract]
		c.mu.RUnlock()
		if ok {
			return inst, nil
		}
	}

	instance, err := factory(c)
	if err != nil {
		return nil, fmt.Errorf("container: error building %q: %w", abstract, err)
	}

	if isSingleton {
		c.mu.Lock()
		// Double-check: another goroutine may have stored an instance while we built ours.
		if existing, ok := c.instances[abstract]; ok {
			c.mu.Unlock()
			return existing, nil
		}
		c.instances[abstract] = instance
		c.mu.Unlock()
	}

	return instance, nil
}

// MustMake resolves a service and panics on error. Useful for required dependencies.
func (c *Container) MustMake(abstract string) any {
	instance, err := c.Make(abstract)
	if err != nil {
		panic(err)
	}
	return instance
}

// MakeInto resolves a service and stores the result into dest (must be a non-nil pointer).
func (c *Container) MakeInto(abstract string, dest any) error {
	instance, err := c.Make(abstract)
	if err != nil {
		return err
	}
	rv := reflect.ValueOf(dest)
	if rv.Kind() != reflect.Ptr || rv.IsNil() {
		return fmt.Errorf("container: dest must be a non-nil pointer, got %T", dest)
	}
	dv := rv.Elem()
	iv := reflect.ValueOf(instance)
	if !iv.Type().AssignableTo(dv.Type()) {
		return fmt.Errorf("container: cannot assign %T to %T", instance, dest)
	}
	dv.Set(iv)
	return nil
}

// Bound reports whether an abstract has a binding (or pre-set instance).
func (c *Container) Bound(abstract string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if _, ok := c.instances[abstract]; ok {
		return true
	}
	_, ok := c.bindings[abstract]
	return ok
}

// goroutineID extracts the current goroutine's ID from the runtime stack
// header ("goroutine 123 [running]:"). Used only for cycle detection.
func goroutineID() uint64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	s := strings.TrimPrefix(string(buf[:n]), "goroutine ")
	if i := strings.IndexByte(s, ' '); i > 0 {
		if id, err := strconv.ParseUint(s[:i], 10, 64); err == nil {
			return id
		}
	}
	return 0
}

// Flush removes all bindings and instances — useful in tests.
func (c *Container) Flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bindings = make(map[string]BindingFunc)
	c.singletons = make(map[string]bool)
	c.instances = make(map[string]any)
	c.aliases = make(map[string]string)
	c.tags = make(map[string][]string)
}
