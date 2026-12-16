package modelinfo

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

// DefaultCatalogURL is the public catalog of models read for what an endpoint does not
// say about its model.
const DefaultCatalogURL = "https://models.dev/api.json"

const (
	catalogFresh = 12 * time.Hour  // how long a download is used
	catalogRetry = 5 * time.Minute // how long a failed download is left alone
)

// The catalog is an object of providers by id. A provider has its models by id, the
// address of its documentation and, not always, the address of its API; a model may be
// served from an address of its own (provider.api). A model's entry is its record as Info
// has it, with canonical_model_id naming the entry of the model's own vendor, as
// "<provider>/<model>". A limit of 0 is one the catalog does not know.
type catalogProvider struct {
	API    string                     `json:"api"`
	Doc    string                     `json:"doc"`
	Models map[string]json.RawMessage `json:"models"`
}

// catalogEntry is one provider's record of a model. It is not written to once the catalog
// is read: lookups share it.
type catalogEntry struct {
	key       string // "<provider>/<model>"; "" for what several entries agree on
	host, api string // of the API it is served from; "" when the catalog gives none
	site      string // without an API address: the domain of the provider's documentation
	canonical string
	Info
	stated map[string]reflect.Value // every value the record states, by its path
}

// at says whether the entry is this host's: its API is on it or, the catalog giving it
// no API address, its provider's documentation is on the same domain.
func (e *catalogEntry) at(host string) bool {
	if e.host != "" {
		return e.host == host
	}
	return e.site != "" && e.site == domain(host)
}

type catalogIndex struct {
	entries    map[string]*catalogEntry
	served     map[[2]string][]*catalogEntry // by API host and model id
	documented map[[2]string][]*catalogEntry // entries with no API address, by documentation domain and model id
	vendors    map[string][]string           // by the model part of a canonical id, in lower case: the canonical ids
	listed     []*catalogEntry               // for searching: vendors' own entries first
}

func parseCatalog(r io.Reader) (*catalogIndex, error) {
	var providers map[string]json.RawMessage
	if err := json.NewDecoder(r).Decode(&providers); err != nil {
		return nil, err
	}
	c := &catalogIndex{entries: map[string]*catalogEntry{}, served: map[[2]string][]*catalogEntry{}, documented: map[[2]string][]*catalogEntry{}, vendors: map[string][]string{}}
	for providerID, raw := range providers {
		var p catalogProvider
		if json.Unmarshal(raw, &p) != nil {
			continue
		}
		for id, raw := range p.Models {
			var more struct {
				Canonical string `json:"canonical_model_id"`
				Provider  struct {
					API string `json:"api"`
				} `json:"provider"`
			}
			e := &catalogEntry{key: providerID + "/" + id}
			if json.Unmarshal(raw, &e.Info) != nil || json.Unmarshal(raw, &more) != nil {
				continue
			}
			if e.host, e.api = apiAddress(p.API); more.Provider.API != "" {
				e.host, e.api = apiAddress(more.Provider.API)
			}
			if e.host == "" {
				doc, _ := apiAddress(p.Doc)
				e.site = domain(doc)
			}
			e.canonical, e.CatalogModel, e.Source = more.Canonical, nil, nil
			if l := e.Limit; l != nil {
				for _, n := range []**int64{&l.Context, &l.Input, &l.Output} {
					if *n != nil && **n <= 0 {
						*n = nil
					}
				}
			}
			if c := e.Cost; c != nil && (c.Input < 0 || c.Output < 0) {
				e.Cost = nil
			}
			e.stated = map[string]reflect.Value{}
			e.each(func(path string, v reflect.Value) {
				if !v.IsNil() {
					e.stated[path] = v
				}
			})
			c.entries[e.key] = e
			if e.host != "" {
				c.served[[2]string{e.host, id}] = append(c.served[[2]string{e.host, id}], e)
			} else if e.site != "" {
				c.documented[[2]string{e.site, id}] = append(c.documented[[2]string{e.site, id}], e)
			}
			if _, model, ok := strings.Cut(e.canonical, "/"); ok {
				if part := strings.ToLower(model); !slices.Contains(c.vendors[part], e.canonical) {
					c.vendors[part] = append(c.vendors[part], e.canonical)
				}
			}
			c.listed = append(c.listed, e)
		}
	}
	slices.SortFunc(c.listed, func(a, b *catalogEntry) int {
		if own := a.canonical == a.key; own != (b.canonical == b.key) {
			if own {
				return -1
			}
			return 1
		}
		return strings.Compare(a.key, b.key)
	})
	return c, nil
}

// apiAddress gives the host of an API address, and the host with the path as far as /v1,
// the form in which two addresses of the same API are equal.
func apiAddress(raw string) (host, api string) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return "", ""
	}
	host = strings.ToLower(u.Hostname())
	return host, host + strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/v1")
}

// serviceHost is the host of an address when it names one service: not an IP address,
// and not a single-label name.
func serviceHost(baseURL string) (host, api string) {
	if host, api = apiAddress(baseURL); net.ParseIP(host) != nil || !strings.Contains(host, ".") {
		return "", ""
	}
	return host, api
}

// domain is the registrable domain of a host, taken as its last two labels; "" for a
// host that has fewer.
func domain(host string) string {
	labels := strings.Split(host, ".")
	if len(labels) < 2 || labels[len(labels)-1] == "" || labels[len(labels)-2] == "" {
		return ""
	}
	return strings.Join(labels[len(labels)-2:], ".")
}

// here is the catalog's entry for a model id as served at an address: under the provider
// whose API is on that host, at that very address when several are and one is, or under a
// provider the catalog gives no API address whose documentation is on the host's domain.
// Several providers found leave what they all say, under no key. nil when none is found.
func (c *catalogIndex) here(baseURL, model string) *catalogEntry {
	host, api := serviceHost(baseURL)
	if host == "" {
		return nil
	}
	found := c.served[[2]string{host, model}]
	if exact := slices.DeleteFunc(slices.Clone(found), func(e *catalogEntry) bool { return e.api != api }); len(exact) > 0 {
		found = exact
	}
	found = append(slices.Clone(found), c.documented[[2]string{domain(host), model}]...)
	switch len(found) {
	case 0:
		return nil
	case 1:
		return found[0]
	}
	// A value they differ on, or one of them leaves out, is nobody's to state.
	all := &catalogEntry{stated: map[string]reflect.Value{}}
	for path, v := range found[0].stated {
		if !slices.ContainsFunc(found[1:], func(e *catalogEntry) bool {
			other, ok := e.stated[path]
			return !ok || !reflect.DeepEqual(v.Interface(), other.Interface())
		}) {
			all.stated[path] = v
		}
	}
	return all
}

// vendorOf is the one canonical id whose model part is this model id, compared without
// case and without a "vendor/" in front; "" when there is none, or more than one.
func (c *catalogIndex) vendorOf(model string) string {
	model = strings.ToLower(model)
	found := slices.Clone(c.vendors[model])
	if i := strings.LastIndex(model, "/"); i >= 0 {
		for _, id := range c.vendors[model[i+1:]] {
			if !slices.Contains(found, id) {
				found = append(found, id)
			}
		}
	}
	if len(found) != 1 || c.entries[found[0]] == nil {
		return ""
	}
	return found[0]
}

// resolve gives what the catalog knows about a model served at baseURL. named is the
// catalog model the config says it is; without one it is worked out, only where there is
// no doubt: the entry for this model id on this host, else the vendor's entry with this
// model id. What the model is and can do comes from that entry. Limits and prices are
// those of a deployment, so they come only from an entry on this host.
func (c *catalogIndex) resolve(baseURL, model string, named *string) Info {
	host, _ := serviceHost(baseURL)
	served := c.here(baseURL, model)
	entry := served
	switch {
	case named != nil:
		// The administrator said which entry: its limits and prices count when it is this host's.
		if entry = c.entries[*named]; entry != nil && entry.at(host) {
			served = entry
		}
	case served == nil:
		// No entry for this id on this host: the vendor's own, by the model's name.
		if entry = c.entries[c.vendorOf(model)]; entry != nil && entry.at(host) {
			served = entry
		}
	case served.key == "":
		// Several providers on this host: the model's vendor, if its name gives one, says what it is.
		if vendor := c.entries[c.vendorOf(model)]; vendor != nil {
			entry = vendor
		}
	}
	var info Info
	take := func(from *catalogEntry, deployment bool) {
		if from == nil {
			return
		}
		info.each(func(path string, v reflect.Value) {
			if stated, ok := from.stated[path]; ok && deployed(path) == deployment {
				v.Set(stated)
			}
		})
	}
	take(entry, false)
	take(served, true)
	if entry != nil && entry.key != "" && named == nil {
		info.CatalogModel = &entry.key
	}
	return info
}

// Match is a catalog model found by a search.
type Match struct {
	ID   string  `json:"id"` // "<provider>/<model>"
	Name *string `json:"name"`
}

// search finds the catalog models whose id or name has every word of q, the entries of
// the models' own vendors first.
func (c *catalogIndex) search(q string, limit int) []Match {
	words := strings.Fields(strings.ToLower(q))
	found := []Match{}
	for _, e := range c.listed {
		text := strings.ToLower(e.key)
		if e.Name != nil {
			text += " " + strings.ToLower(*e.Name)
		}
		if !slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(text, w) }) {
			if found = append(found, Match{ID: e.key, Name: e.Name}); len(found) == limit {
				break
			}
		}
	}
	return found
}

// catalog is the whole public catalog, downloaded and searched here, so that no model
// name leaves the server.
type catalog struct {
	url    string
	client *http.Client

	mu      sync.Mutex
	current *catalogIndex
	loaded  time.Time
	tried   time.Time
	loading chan struct{} // closed when the running download ends
}

// index gives the catalog, downloading it when there is none or it is old. A download runs
// on its own time; a caller waits for it only as long as ctx allows, and gets the previous
// copy, or nil, when it is not there in time or fails.
func (c *catalog) index(ctx context.Context) *catalogIndex {
	c.mu.Lock()
	if c.current != nil && time.Since(c.loaded) < catalogFresh {
		defer c.mu.Unlock()
		return c.current
	}
	if c.loading == nil && (c.tried.IsZero() || time.Since(c.tried) >= catalogRetry) {
		c.loading, c.tried = make(chan struct{}), time.Now()
		go c.download(c.loading)
	}
	loading, previous := c.loading, c.current
	c.mu.Unlock()
	if loading == nil {
		return previous
	}
	select {
	case <-loading:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.current
	case <-ctx.Done():
		return previous
	}
}

func (c *catalog) download(done chan struct{}) {
	var fresh *catalogIndex
	if res, err := c.client.Get(c.url); err == nil {
		if res.StatusCode == http.StatusOK {
			fresh, _ = parseCatalog(io.LimitReader(res.Body, 128<<20))
		}
		res.Body.Close()
	}
	c.mu.Lock()
	if fresh != nil {
		c.current, c.loaded = fresh, time.Now()
	}
	c.loading = nil
	c.mu.Unlock()
	close(done)
}
