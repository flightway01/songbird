package config

import (
	"fmt"

	"go.yaml.in/yaml/v3"
)

// poolRemoved explains what replaced the machine pool, for configs written
// for an earlier version.
const poolRemoved = "the machine pool was removed; use an ordinary backend instead: " +
	"where: own for a model server on your own hardware, or where: rented for a model served remotely"

// removedSettings finds settings an earlier version accepted that no longer
// exist: a top-level pool section and backends of kind pool. Each is named
// with what to use instead, rather than reported as an unknown field.
func removedSettings(root *yaml.Node) Errors {
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	var out Errors
	top := root.Content[0]
	for i := 0; i+1 < len(top.Content); i += 2 {
		k, v := top.Content[i], top.Content[i+1]
		switch {
		case k.Value == "pool":
			out = append(out, FieldError{Path: "pool", Line: k.Line, Message: poolRemoved})
		case k.Value == "backends" && v.Kind == yaml.SequenceNode:
			for j, b := range v.Content {
				if b.Kind != yaml.MappingNode {
					continue
				}
				for n := 0; n+1 < len(b.Content); n += 2 {
					bk, bv := b.Content[n], b.Content[n+1]
					if bk.Value == "kind" && bv.Value == "pool" {
						out = append(out, FieldError{Path: fmt.Sprintf("backends[%d].kind", j), Line: bv.Line, Message: poolRemoved})
					}
				}
			}
		}
	}
	return out
}
