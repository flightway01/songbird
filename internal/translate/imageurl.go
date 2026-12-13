package translate

import (
	"bytes"
	"strconv"
	"strings"
)

// ImageURLField returns the path of the first image given by URL (rather
// than inline data) in a request of the client protocol ("openai" or
// "anthropic"), or "" if there is none. A backend that fetches such a URL
// can be made to reach any address, so the gateway can refuse them.
func ImageURLField(protocol string, body []byte) string {
	marker := []byte(`"image_url"`)
	if protocol == "anthropic" {
		marker = []byte(`"url"`)
	}
	if !bytes.Contains(body, marker) {
		return ""
	}
	in, err := decodeObject(body)
	if err != nil {
		return ""
	}
	var found string
	var walk func(v any, at string)
	walk = func(v any, at string) {
		if found != "" {
			return
		}
		switch x := v.(type) {
		case map[string]any:
			if protocol == "openai" {
				if iu, ok := x["image_url"]; ok {
					u, _ := asString(iu)
					if o, ok := asObject(iu); ok {
						u, _ = asString(o["url"])
					}
					if u != "" && !strings.HasPrefix(u, "data:") {
						found = at + ".image_url.url"
						return
					}
				}
			} else if t, _ := asString(x["type"]); t == "url" {
				if _, ok := x["url"]; ok {
					found = at + ".url"
					return
				}
			}
			for k, c := range x {
				if k == "tools" || k == "tool_choice" {
					continue // schemas may say "url" without being an image
				}
				walk(c, at+"."+k)
			}
		case []any:
			for i, c := range x {
				walk(c, at+"["+strconv.Itoa(i)+"]")
			}
		}
	}
	walk(in, "")
	return strings.TrimPrefix(found, ".")
}
