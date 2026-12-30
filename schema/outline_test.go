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
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSchema_Outline(t *testing.T) {
	str := &Schema{Type: String}
	category := &Schema{Type: Object, Properties: map[string]*Schema{"name": str}}
	// a category contains other categories
	category.Properties["children"] = &Schema{Type: Array, Items: category}
	sx := &Schema{Type: Object, Properties: map[string]*Schema{
		"commits": {Type: Array, Description: "the commits", Items: &Schema{Type: Object,
			Required: []string{"id"}, Properties: map[string]*Schema{
				"id":     {Type: String, Description: "the full\n  SHA", Pattern: "^[a-f0-9]+$"},
				"author": {Type: Object, Properties: map[string]*Schema{"name": str}},
				"tags":   {Type: Array, Items: str},
			}}},
		"contact": {OneOf: []*Schema{
			{Type: Object, Properties: map[string]*Schema{"kind": str, "email": str}},
			{Type: Object, Properties: map[string]*Schema{"kind": str, "phone": str}},
		}},
		"category": category,
	}}
	assert.Equal(t, `- category
  - children (list)
  - name
- commits (list): the commits
  - author
    - name
  - id: the full SHA
  - tags (list)
- contact
  - email
  - kind
  - phone`, sx.Outline())
	assert.Empty(t, str.Outline())
	assert.Empty(t, (*Schema)(nil).Outline())
}
