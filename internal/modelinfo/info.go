// Package modelinfo is what an installation knows about a model besides its name: what it
// is, what it can do, its limits and its prices. Nothing here is built in. Every value was
// set by the administrator, stated by the model's own endpoint, or read from a public
// catalog, and a value none of them gave is null.
package modelinfo

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Where a value came from. A value from an earlier source is never replaced by a later one.
const (
	FromManual   = "manual"
	FromEndpoint = "endpoint"
	FromCatalog  = "catalog"
)

var rank = map[string]int{FromManual: 0, FromEndpoint: 1, FromCatalog: 2}

// Info is a model's record, with the fields named as the catalog names them.
type Info struct {
	// CatalogModel says which catalog model this is, as "<provider>/<model>". A model
	// config shows it beside its info, not in it.
	CatalogModel *string `json:"catalog_model,omitempty"`

	Name             *string           `json:"name"`
	Description      *string           `json:"description"`
	Family           *string           `json:"family"`
	ReleaseDate      *string           `json:"release_date"`
	Knowledge        *string           `json:"knowledge"`
	OpenWeights      *bool             `json:"open_weights"`
	Status           *string           `json:"status"`
	Modalities       *Modalities       `json:"modalities"`
	Attachment       *bool             `json:"attachment"`
	ToolCall         *bool             `json:"tool_call"`
	Reasoning        *bool             `json:"reasoning"`
	ReasoningOptions []ReasoningOption `json:"reasoning_options"`
	Interleaved      json.RawMessage   `json:"interleaved"`
	StructuredOutput *bool             `json:"structured_output"`
	Temperature      *bool             `json:"temperature"`
	Limit            *Limit            `json:"limit"`
	Cost             *Cost             `json:"cost"`

	// Source names where each value came from, by its path: "name", "limit.context",
	// "modalities.input", "cost" (its prices come together) and so on.
	Source map[string]string `json:"source,omitempty"`
}

type Modalities struct {
	Input  []string `json:"input"`
	Output []string `json:"output"`
}

// ReasoningOption is one way a model's thinking is set: {"type":"effort","values":[...]},
// {"type":"budget_tokens","min":..,"max":..} or {"type":"toggle"}.
type ReasoningOption struct {
	Type   string   `json:"type"`
	Values []string `json:"values,omitempty"`
	Min    *int64   `json:"min,omitempty"`
	Max    *int64   `json:"max,omitempty"`
}

// Limit is in tokens.
type Limit struct {
	Context *int64 `json:"context"`
	Input   *int64 `json:"input"`
	Output  *int64 `json:"output"`
}

// Cost is in USD per million tokens.
type Cost struct {
	Input      float64  `json:"input"`
	Output     float64  `json:"output"`
	CacheRead  *float64 `json:"cache_read"`
	CacheWrite *float64 `json:"cache_write"`
	Reasoning  *float64 `json:"reasoning,omitempty"`
}

// A cost is its input and output price at least.
func (c *Cost) UnmarshalJSON(raw []byte) error {
	type plain Cost
	v := struct {
		Input  *float64 `json:"input"`
		Output *float64 `json:"output"`
		*plain
	}{plain: (*plain)(c)}
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	if v.Input == nil || v.Output == nil {
		return fmt.Errorf("a cost needs input and output")
	}
	c.Input, c.Output = *v.Input, *v.Output
	return nil
}

// USD prices token counts with the four basic prices; a price by tier, for audio or for
// reasoning is not applied. Cache tokens with no price of their own are priced as input.
func (c *Cost) USD(input, output, cacheRead, cacheWrite int64) float64 {
	read, write := c.Input, c.Input
	if c.CacheRead != nil {
		read = *c.CacheRead
	}
	if c.CacheWrite != nil {
		write = *c.CacheWrite
	}
	return (float64(input)*c.Input + float64(output)*c.Output + float64(cacheRead)*read + float64(cacheWrite)*write) / 1e6
}

// EffortValues are the thinking levels the model lists, nil when it lists none.
func (i *Info) EffortValues() []string {
	for _, o := range i.ReasoningOptions {
		if o.Type == "effort" && len(o.Values) > 0 {
			return o.Values
		}
	}
	return nil
}

// each visits every value of the record that has a source of its own: each field, and
// each field of limit and of modalities. A value is unknown while it is nil.
func (i *Info) each(visit func(path string, v reflect.Value)) {
	if i.Limit == nil {
		i.Limit = &Limit{}
	}
	if i.Modalities == nil {
		i.Modalities = &Modalities{}
	}
	if i.Source == nil {
		i.Source = map[string]string{}
	}
	walk(reflect.ValueOf(i).Elem(), "", visit)
	if *i.Limit == (Limit{}) {
		i.Limit = nil
	}
	if i.Modalities.Input == nil && i.Modalities.Output == nil {
		i.Modalities = nil
	}
	if len(i.Source) == 0 {
		i.Source = nil
	}
}

func walk(s reflect.Value, prefix string, visit func(string, reflect.Value)) {
	for n := range s.NumField() {
		f := s.Field(n)
		name, _, _ := strings.Cut(s.Type().Field(n).Tag.Get("json"), ",")
		switch f.Interface().(type) {
		case map[string]string:
		case *Limit, *Modalities:
			walk(f.Elem(), name+".", visit)
		default:
			// An empty list states nothing, and neither does a null read back as JSON.
			if raw, isJSON := f.Interface().(json.RawMessage); f.Kind() == reflect.Slice && (f.Len() == 0 || isJSON && string(raw) == "null") {
				f.SetZero()
			}
			visit(prefix+name, f)
		}
	}
}

// tidy puts the record in the one form it has for what it knows.
func (i *Info) tidy() { i.each(func(string, reflect.Value) {}) }

// Lift takes catalog_model out of the record, for showing it beside the record.
func (i *Info) Lift() *string {
	named := i.CatalogModel
	i.CatalogModel = nil
	return named
}

func (i Info) empty() bool {
	known := false
	i.each(func(_ string, v reflect.Value) { known = known || !v.IsNil() })
	return !known
}

// deployed tells the values of a deployment, its limits and prices, from those of the
// model itself.
func deployed(path string) bool { return path == "cost" || strings.HasPrefix(path, "limit.") }

// Fill takes what a source states now. A value an earlier source gave stays, and so does
// one a later source gave where this source says nothing; what this same source said
// before is replaced, and dropped when it no longer says it.
func (i *Info) Fill(from Info, source string) {
	stated := map[string]reflect.Value{}
	from.each(func(path string, v reflect.Value) { stated[path] = v })
	i.each(func(path string, v reflect.Value) {
		src, held := stated[path], i.Source[path]
		if !v.IsNil() && held != source && (rank[held] < rank[source] || src.IsNil()) {
			return
		}
		v.Set(src)
		if src.IsNil() {
			delete(i.Source, path)
		} else {
			i.Source[path] = source
		}
	})
}

// DropPulled forgets what the endpoint and the catalog said, for a config that now points
// at another model.
func (i *Info) DropPulled() {
	i.Fill(Info{}, FromEndpoint)
	i.Fill(Info{}, FromCatalog)
}

// Set applies what the administrator wrote: an object with the values to set, each null
// to clear it. limit and modalities are set value by value; null for all clears the record.
func (i *Info) Set(raw json.RawMessage) error {
	if raw == nil {
		return nil
	}
	if isNull(raw) {
		*i = Info{}
		return nil
	}
	given := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &given); err != nil {
		return fmt.Errorf("info must be an object or null")
	}
	for _, group := range []string{"limit", "modalities"} {
		value, ok := given[group]
		if !ok {
			continue
		}
		delete(given, group)
		within := map[string]json.RawMessage{}
		if isNull(value) {
			i.each(func(path string, _ reflect.Value) {
				if strings.HasPrefix(path, group+".") {
					given[path] = value
				}
			})
		} else if err := json.Unmarshal(value, &within); err != nil {
			return fmt.Errorf("info.%s must be an object or null", group)
		}
		for field, v := range within {
			given[group+"."+field] = v
		}
	}
	var err error
	i.each(func(path string, v reflect.Value) {
		value, ok := given[path]
		delete(given, path)
		switch {
		case !ok || err != nil:
		case isNull(value):
			v.SetZero()
			delete(i.Source, path)
		default:
			fresh := reflect.New(v.Type())
			dec := json.NewDecoder(bytes.NewReader(value))
			dec.DisallowUnknownFields()
			if dec.Decode(fresh.Interface()) != nil {
				err = fmt.Errorf("%s is not in the form it takes", path)
				return
			}
			v.Set(fresh.Elem())
			i.Source[path] = FromManual
		}
	})
	if err != nil {
		return err
	}
	for field := range given {
		return fmt.Errorf("info has no field %q", field)
	}
	return i.valid()
}

func (i *Info) valid() error {
	if l := i.Limit; l != nil {
		for _, n := range []*int64{l.Context, l.Input, l.Output} {
			if n != nil && *n <= 0 {
				return fmt.Errorf("a limit is a positive number of tokens")
			}
		}
	}
	if c := i.Cost; c != nil {
		for _, p := range []*float64{&c.Input, &c.Output, c.CacheRead, c.CacheWrite, c.Reasoning} {
			if p != nil && *p < 0 {
				return fmt.Errorf("a price is in USD per million tokens, and not negative")
			}
		}
	}
	if m := i.CatalogModel; m != nil {
		if provider, model, ok := strings.Cut(*m, "/"); !ok || provider == "" || model == "" {
			return fmt.Errorf(`catalog_model is "<provider>/<model>"`)
		}
	}
	if slices.ContainsFunc(i.ReasoningOptions, func(o ReasoningOption) bool { return o.Type == "" }) {
		return fmt.Errorf("each of reasoning_options needs a type")
	}
	return nil
}

func isNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }
