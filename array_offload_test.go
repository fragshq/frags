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
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fragshq/frags/resources"
	"github.com/fragshq/frags/schema"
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

// offloadFixture returns an internal database, and the functions of two collections: crm_list, that returns the given
// result, and store_query, that can query the internal database. store_other is one more function of the same collection.
func offloadFixture(t *testing.T, result any) (*zealql.Database, ExternalFunctions) {
	db, err := zealql.NewDatabase()
	assert.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	fn := func(_ *util.FragsContext, _ map[string]any) (any, error) { return result, nil }
	return db, ExternalFunctions{}.WithFunctions(ExternalFunctions{
		"list":  {Name: "list", Collection: "crm", Func: fn},
		"query": {Name: "query", Collection: "store", Func: fn, QueriesInternalDb: true},
		"other": {Name: "other", Collection: "store", Func: fn},
	})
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
		{name: "empty objects", tools: both, call: "crm_list",
			result: []any{map[string]any{}, map[string]any{}}, threshold: 2},
		{name: "insert failure", tools: both, call: "crm_list", result: []any{map[string]any{"a": 1, "A": 2}}, threshold: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, fx := offloadFixture(t, tt.result)
			options := []RunnerOption{WithExternalFunctions(fx)}
			if !tt.disabled {
				options = append(options, WithArrayOffload(tt.threshold, false))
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
			original := maps.Clone(tt.result)
			db, fx := offloadFixture(t, tt.result)
			runner := NewRunner(NewSessionManager(), resources.NewDummyResourceLoader(), NewDummyAi(),
				WithExternalFunctions(fx), WithInternalDatabase(db), WithArrayOffload(100, false))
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

func TestWithArrayOffload(t *testing.T) {
	tests := []struct {
		name     string
		options  []RunnerOption
		enabled  bool
		minRows  int
		autoStep bool
	}{
		{name: "not set"},
		{name: "explicit rows", options: []RunnerOption{WithArrayOffload(5, true)}, enabled: true, minRows: 5, autoStep: true},
		{name: "zero rows", options: []RunnerOption{WithArrayOffload(0, false)}, enabled: true, minRows: DefaultArrayOffloadMinRows},
		{name: "negative rows", options: []RunnerOption{WithArrayOffload(-1, false)}, enabled: true, minRows: DefaultArrayOffloadMinRows},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := NewRunner(NewSessionManager(), resources.NewDummyResourceLoader(), NewDummyAi(), tt.options...)
			minRows, enabled := runner.ArrayOffload()
			assert.Equal(t, tt.enabled, enabled)
			assert.Equal(t, tt.minRows, minRows)
			assert.Equal(t, tt.autoStep, runner.arrayOffload.autoPrePrompt)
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

// offloadAsk is a request received by offloadAi
type offloadAsk struct {
	text   string
	tools  []string
	schema *schema.Schema
	// tables are the tables in the internal database when the request was received
	tables []string
}

// offloadAi is an AI that calls crm_list whenever it's available, and records the requests it receives. Requests that
// contain failOn, if set, fail after calling the function.
type offloadAi struct {
	functions ExternalFunctions
	asks      *[]offloadAsk
	failOn    string
}

func (a *offloadAi) Ask(ctx *util.FragsContext, text string, sx *schema.Schema, tools ToolDefinitions, runner ExportableRunner, _ ...resources.ResourceData) ([]byte, error) {
	resolved, err := tools.Resolve(a.functions)
	if err != nil {
		return nil, err
	}
	ask := offloadAsk{text: text, tools: exposedNames(resolved), schema: sx}
	if runner.DB() != nil {
		ask.tables = runner.DB().ListTables()
	}
	*a.asks = append(*a.asks, ask)
	if _, ok := resolved.Lookup("crm_list"); ok {
		if _, err := resolved.Run(ctx, "crm_list", nil, runner); err != nil {
			return nil, err
		}
	}
	if a.failOn != "" && strings.Contains(text, a.failOn) {
		return nil, errors.New("ask failed")
	}
	return []byte(`{"users":"x"}`), nil
}
func (a *offloadAi) New() Ai                          { return a }
func (a *offloadAi) SetFunctions(_ ExternalFunctions) {}
func (a *offloadAi) SetSystemPrompt(_ string)         {}
func (a *offloadAi) RunFunction(_ *util.FragsContext, _ FunctionCaller, _ ExportableRunner) (any, error) {
	return nil, nil
}

func TestRunner_ArrayOffloadPrePrompt(t *testing.T) {
	const withSchema = `
schema:
  type: object
  properties:
    users:
      type: string
      description: the names of the users
      x-session: s1
`
	const sessions = `
sessions:
  s1:
    prePrompt: get the users
    prompt: present the {{.params.what}}
    tools:
      - {name: crm, type: collection}
      - {name: store, type: collection}
`
	tests := []struct {
		name     string
		plan     string
		options  []RunnerOption
		asks     int
		injected bool
	}{
		{name: "enabled", plan: sessions + withSchema, options: []RunnerOption{WithArrayOffload(0, true)}, asks: 3, injected: true},
		{name: "enabled without schema", plan: sessions, options: []RunnerOption{WithArrayOffload(0, true)}, asks: 3, injected: true},
		{name: "disabled", plan: sessions + withSchema, options: []RunnerOption{WithArrayOffload(0, false)}, asks: 2},
		{name: "offload disabled", plan: sessions + withSchema, asks: 2},
		{name: "nothing offloaded", plan: sessions + withSchema,
			options: []RunnerOption{WithArrayOffload(101, true)}, asks: 2},
		{name: "no prompt", plan: strings.Replace(sessions, "    prompt: present the {{.params.what}}\n", "", 1),
			options: []RunnerOption{WithArrayOffload(0, true)}, asks: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, fx := offloadFixture(t, largeRows())
			mgr := NewSessionManager()
			assert.NoError(t, mgr.FromYAML([]byte(tt.plan)))
			asks := make([]offloadAsk, 0)
			runner := NewRunner(mgr, resources.NewDummyResourceLoader(), &offloadAi{functions: fx, asks: &asks},
				append([]RunnerOption{WithExternalFunctions(fx), WithInternalDatabase(db)}, tt.options...)...)
			_, err := runner.Run(util.NewFragsContext(time.Minute), map[string]any{"what": "users"})
			assert.NoError(t, err)
			if !assert.Len(t, asks, tt.asks) || !tt.injected {
				return
			}
			injected := asks[1]
			// only the query tool is available, and the output is not structured
			assert.Equal(t, []string{"store_query"}, injected.tools)
			assert.Nil(t, injected.schema)
			assert.Contains(t, injected.text, "present the users")
			// the fields are listed without exposing the output format
			assert.Equal(t, strings.Contains(tt.plan, "schema:"), strings.Contains(injected.text, "- users: the names of the users\n"))
			assert.NotContains(t, injected.text, "x-session")
			assert.NotContains(t, injected.text, "{")
			// the prompt is not affected
			assert.Equal(t, "present the users", asks[2].text)
			assert.Empty(t, asks[2].tools)
		})
	}
}

func TestRunner_ArrayOffload_DropsTables(t *testing.T) {
	const plan = `
sessions:
  s1:
    iterateOn: params.regions
    prePrompt:
      - get the users
      - get more users
    prompt: present the users
    tools:
      - {name: crm, type: collection}
      - {name: store, type: collection}
`
	tests := []struct {
		name   string
		failOn string
		// tables is the number of tables in the database at each request, including the one that is not offloaded
		tables []int
	}{
		// two iterations of: first pre-prompt, second pre-prompt, automatic pre-prompt, prompt
		{name: "success", tables: []int{1, 2, 3, 1, 1, 2, 3, 1}},
		{name: "pre-prompt fails", failOn: "get more users", tables: []int{1, 2}},
		{name: "automatic pre-prompt fails", failOn: "<next_step>", tables: []int{1, 2, 3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, fx := offloadFixture(t, largeRows())
			_, err := db.Insert("kept", largeRows())
			assert.NoError(t, err)
			mgr := NewSessionManager()
			assert.NoError(t, mgr.FromYAML([]byte(plan)))
			asks := make([]offloadAsk, 0)
			runner := NewRunner(mgr, resources.NewDummyResourceLoader(),
				&offloadAi{functions: fx, asks: &asks, failOn: tt.failOn},
				WithExternalFunctions(fx), WithInternalDatabase(db), WithArrayOffload(0, true))

			_, err = runner.Run(util.NewFragsContext(time.Minute), map[string]any{"regions": []any{"eu", "us"}})
			assert.Equal(t, tt.failOn != "", err != nil)

			tables := make([]int, 0)
			for _, ask := range asks {
				assert.Contains(t, ask.tables, "kept")
				tables = append(tables, len(ask.tables))
			}
			assert.Equal(t, tt.tables, tables)
			assert.Equal(t, []string{"kept"}, db.ListTables())
		})
	}
}
