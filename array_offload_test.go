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

package frags

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fragshq/frags/resources"
	"github.com/fragshq/frags/util"
	"github.com/fragshq/zealql"
	"github.com/stretchr/testify/assert"
)

func largeRows() []any {
	rows := make([]any, 0)
	for i := range 100 {
		rows = append(rows, map[string]any{"id": i, "name": strings.Repeat("x", 20)})
	}
	return rows
}

func TestResolvedTools_Run_ArrayOffload(t *testing.T) {
	both := ToolDefinitions{{Name: "crm", Type: ToolTypeCollection}, {Name: "store", Type: ToolTypeCollection}}
	mixed := append(largeRows(), "not an object")
	tests := []struct {
		name      string
		tools     ToolDefinitions
		call      string
		result    any
		noDb      bool
		disabled  bool
		threshold int
		stored    bool
	}{
		{name: "stored", tools: both, call: "crm_list", result: largeRows(), threshold: 100, stored: true},
		{name: "disabled", tools: both, call: "crm_list", result: largeRows(), threshold: 100, disabled: true},
		{name: "no database", tools: both, call: "crm_list", result: largeRows(), threshold: 100, noDb: true},
		{name: "query tool not exposed", tools: both[:1], call: "crm_list", result: largeRows(), threshold: 100},
		{name: "query tool excluded by allowlist", tools: ToolDefinitions{both[0], {Name: "store",
			Type: ToolTypeCollection, Allowlist: &[]string{"other"}}}, call: "crm_list", result: largeRows(), threshold: 100},
		{name: "query tool result", tools: both, call: "store_query", result: largeRows(), threshold: 100},
		{name: "below threshold", tools: both, call: "crm_list", result: largeRows(), threshold: 101},
		{name: "nested array", tools: both, call: "crm_list",
			result: map[string]any{"data": map[string]any{"items": largeRows()}}, threshold: 100},
		{name: "single large element", tools: both, call: "crm_list",
			result: []any{map[string]any{"text": strings.Repeat("x", 200*1024)}}, threshold: 2},
		{name: "object without query tool", tools: both[:1], call: "crm_list",
			result: map[string]any{"items": largeRows()}, threshold: 100},
		{name: "mixed array", tools: both, call: "crm_list", result: mixed, threshold: 100},
		{name: "insert failure", tools: both, call: "crm_list", result: []any{map[string]any{"a": 1, "A": 2}}, threshold: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fn := func(_ *util.FragsContext, _ map[string]any) (any, error) { return tt.result, nil }
			fx := ExternalFunctions{}.WithFunctions(ExternalFunctions{
				"list":  {Name: "list", Collection: "crm", Func: fn},
				"query": {Name: "query", Collection: "store", Func: fn, QueriesInternalDb: true},
				"other": {Name: "other", Collection: "store", Func: fn},
			})
			options := []RunnerOption{WithExternalFunctions(fx), WithArrayOffloadMinRows(tt.threshold)}
			db, err := zealql.NewDatabase()
			assert.NoError(t, err)
			defer func() { _ = db.Close() }()
			if !tt.disabled {
				options = append(options, WithArrayOffload())
			}
			if !tt.noDb {
				options = append(options, WithInternalDatabase(db))
			}
			runner := NewRunner(NewSessionManager(), resources.NewDummyResourceLoader(), NewDummyAi(), options...)
			resolved, err := tt.tools.Resolve(fx)
			assert.NoError(t, err)
			ctx := util.NewFragsContext(time.Minute)

			out, err := resolved.Run(ctx, tt.call, map[string]any{"q": "a > b */"}, &runner)
			assert.NoError(t, err)
			if !tt.stored {
				assert.Equal(t, tt.result, out)
				assert.Empty(t, db.ListTables())
				return
			}
			receipt := out.(map[string]any)
			assert.Equal(t, 100, receipt["row_count"])
			assert.Len(t, receipt["sample_rows"], 2)
			assert.Contains(t, receipt["message"], "store_query")
			assert.Contains(t, receipt["table_schema"], `/* result of crm_list({"q":"a > b * /"}) */`)
			rows, err := db.Query(fmt.Sprintf("SELECT count(*) AS n FROM %s", receipt["table_name"]))
			assert.NoError(t, err)
			assert.EqualValues(t, 100, rows[0]["n"])

			// explicit calls, such as preCalls and scripts, always get the actual data
			direct, err := runner.RunFunction(ctx, "crm:list", nil)
			assert.NoError(t, err)
			assert.Equal(t, tt.result, direct)
		})
	}
}

func TestResolvedTools_Run_ArrayOffload_Object(t *testing.T) {
	small := []any{map[string]any{"id": 1}}
	tests := []struct {
		name   string
		result map[string]any
		stored []string
	}{
		{name: "single field", result: map[string]any{"result": largeRows()}, stored: []string{"result"}},
		{name: "paginated", result: map[string]any{"items": largeRows(), "next_cursor": "abc", "total": 4210},
			stored: []string{"items"}},
		{name: "multiple arrays", result: map[string]any{"users": largeRows(), "deal-list": largeRows(), "tags": small},
			stored: []string{"users", "deal-list"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, err := zealql.NewDatabase()
			assert.NoError(t, err)
			defer func() { _ = db.Close() }()
			original := maps.Clone(tt.result)
			fx := ExternalFunctions{}.WithFunctions(ExternalFunctions{
				"list": {Name: "list", Collection: "crm",
					Func: func(_ *util.FragsContext, _ map[string]any) (any, error) { return tt.result, nil }},
				"query": {Name: "query", Collection: "store", QueriesInternalDb: true},
			})
			runner := NewRunner(NewSessionManager(), resources.NewDummyResourceLoader(), NewDummyAi(),
				WithExternalFunctions(fx), WithInternalDatabase(db), WithArrayOffload(),
				WithArrayOffloadMinRows(100))
			resolved, err := ToolDefinitions{{Name: "crm", Type: ToolTypeCollection},
				{Name: "store", Type: ToolTypeCollection}}.Resolve(fx)
			assert.NoError(t, err)

			res, err := resolved.Run(util.NewFragsContext(time.Minute), "crm_list", nil, &runner)
			assert.NoError(t, err)
			out := res.(map[string]any)
			assert.Len(t, out, len(original))
			assert.Len(t, db.ListTables(), len(tt.stored))
			for field, value := range original {
				if !slices.Contains(tt.stored, field) {
					assert.Equal(t, value, out[field])
					continue
				}
				receipt := out[field].(map[string]any)
				assert.Contains(t, receipt["table_schema"], fmt.Sprintf("/* field %q of the result of crm_list() */", field))
				// the table name must be usable without quotes
				assert.Regexp(t, `^crm_list_\w+$`, receipt["table_name"])
				rows, err := db.Query(fmt.Sprintf("SELECT count(*) AS n FROM %s", receipt["table_name"]))
				assert.NoError(t, err)
				assert.EqualValues(t, 100, rows[0]["n"])
			}
			// the object returned by the function is not modified
			assert.Equal(t, original, tt.result)
		})
	}
}

func TestDescribeCall(t *testing.T) {
	assert.Equal(t, "crm_list()", describeCall("crm_list", nil))
	assert.Equal(t, `crm_list({"max":2,"name":"a"})`, describeCall("crm_list", map[string]any{"name": "a", "max": 2}))
	long := describeCall("crm_list", map[string]any{"text": strings.Repeat("è", 2000)})
	assert.Less(t, len(long), callDescriptionMaxBytes+50)
	assert.True(t, utf8.ValidString(long))
}
