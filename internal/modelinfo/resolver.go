package modelinfo

import (
	"context"
	"net/http"
	"time"
)

// pullTimeout bounds everything asked for one model, so that saving a model never waits
// long for information it can be saved without.
const pullTimeout = 4 * time.Second

// Resolver gets model information from endpoints and from the catalog.
type Resolver struct {
	endpoints *http.Client
	catalog   *catalog // nil: no catalog
}

// NewResolver reads the catalog at catalogURL; "" turns the catalog off.
func NewResolver(catalogURL string) *Resolver {
	// An endpoint is asked the way a turn calls it: directly, whatever proxy the server's
	// environment names for the catalog.
	direct := http.DefaultTransport.(*http.Transport).Clone()
	direct.Proxy = nil
	r := &Resolver{endpoints: &http.Client{
		Transport: direct,
		// An endpoint that redirects would be sent the key at an address nobody entered.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if catalogURL != "" {
		r.catalog = &catalog{url: catalogURL, client: &http.Client{Timeout: 2 * time.Minute}}
	}
	return r
}

// Pull gets what the endpoint and the catalog say about one model; named is the catalog
// model the administrator said it is, nil to have it worked out. Each answer is nil when
// its source could not be asked in time.
func (r *Resolver) Pull(ctx context.Context, ep Endpoint, model string, named *string) (endpoint, fromCatalog *Info) {
	ctx, cancel := context.WithTimeout(ctx, pullTimeout)
	defer cancel()
	found := make(chan *Info, 1)
	go func() { found <- r.lookup(ctx, ep.BaseURL, model, named) }()
	return r.ask(ctx, ep, model), <-found
}

func (r *Resolver) lookup(ctx context.Context, baseURL, model string, named *string) *Info {
	if r.catalog == nil {
		return nil
	}
	c := r.catalog.index(ctx)
	if c == nil {
		return nil
	}
	info := c.resolve(baseURL, model, named)
	return &info
}

// Discover lists the models of an endpoint, each with what the endpoint says about it and,
// for the rest, what the catalog says.
func (r *Resolver) Discover(ctx context.Context, ep Endpoint) ([]Model, error) {
	ctx, cancel := context.WithTimeout(ctx, pullTimeout)
	defer cancel()
	models, err := r.list(ctx, ep)
	if err != nil {
		return nil, err
	}
	for i := range models {
		m := &models[i]
		stated := m.Info
		m.Info = Info{}
		m.Info.Fill(stated, FromEndpoint)
		if found := r.lookup(ctx, ep.BaseURL, m.ID, nil); found != nil {
			m.Info.Fill(*found, FromCatalog)
		}
		m.CatalogModel = m.Info.Lift()
	}
	return models, nil
}

// Search finds catalog models by the words of q, at most limit of them.
func (r *Resolver) Search(ctx context.Context, q string, limit int) []Match {
	if r.catalog != nil {
		ctx, cancel := context.WithTimeout(ctx, pullTimeout)
		defer cancel()
		if c := r.catalog.index(ctx); c != nil {
			return c.search(q, limit)
		}
	}
	return []Match{}
}
