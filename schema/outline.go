/*
 * Copyright (C) 2025 Simone Pezzano
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as
 * published by the Free Software Foundation, either version 3 of the
 * License, or (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

package schema

import (
	"maps"
	"slices"
	"strings"
)

// Outline returns the fields of the schema as an indented list of names and descriptions, one per line, meant to be read
// by a person or an LLM. Arrays are marked as lists, and followed by the fields of their items. The fields of all the
// oneOf and anyOf alternatives are included, as there is no way to know which one will apply. Anything about the format,
// such as types and constraints, is left out. It returns an empty string if the schema is nil or has no fields.
func (s *Schema) Outline() string {
	return strings.Join(outlineFields(s, 0, nil), "\n")
}

// outlineFields returns the lines of the outline (see Schema.Outline). Depth is the indentation level. Parents are the
// schemas being outlined, and prevent recursive schemas from looping forever.
func outlineFields(s *Schema, depth int, parents []*Schema) []string {
	if s == nil || slices.Contains(parents, s) {
		return nil
	}
	parents = append(slices.Clone(parents), s)
	// alternatives often share some fields, so they are merged, not to list the same field more than once
	properties := collectProperties(s, parents)
	lines := make([]string, 0)
	for _, name := range slices.Sorted(maps.Keys(properties)) {
		field := properties[name]
		line := strings.Repeat("  ", depth) + "- " + name
		description := field.Description
		if field.Type == Array {
			line += " (list)"
			if description == "" && field.Items != nil {
				description = field.Items.Description
			}
		}
		if description != "" {
			// descriptions may span multiple lines, which would break the list
			line += ": " + strings.Join(strings.Fields(description), " ")
		}
		lines = append(lines, line)
		lines = append(lines, outlineFields(field, depth+1, parents)...)
	}
	return lines
}

// collectProperties returns the properties of an object, of the items of an array, and of all the oneOf and anyOf
// alternatives. If more of them define the same property, the first one wins.
func collectProperties(s *Schema, parents []*Schema) map[string]*Schema {
	properties := make(map[string]*Schema)
	for name, property := range s.Properties {
		if property != nil {
			properties[name] = property
		}
	}
	for _, nested := range slices.Concat([]*Schema{s.Items}, s.OneOf, s.AnyOf) {
		if nested == nil || slices.Contains(parents, nested) {
			continue
		}
		for name, property := range collectProperties(nested, append(slices.Clone(parents), nested)) {
			if _, ok := properties[name]; !ok {
				properties[name] = property
			}
		}
	}
	return properties
}
