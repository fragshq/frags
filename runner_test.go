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
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/fragshq/frags/resources"
	"github.com/fragshq/frags/util"
	"github.com/fragshq/zealql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunner_Run(t *testing.T) {
	sessionData, _ := os.ReadFile("test_data/sessions.yaml")
	mgr := NewSessionManager()
	err := mgr.FromYAML(sessionData)
	assert.Nil(t, err)
	ai := NewDummyAi()
	runner := NewRunner(mgr, resources.NewDummyResourceLoader(), ai)
	out, err := runner.Run(util.NewFragsContext(time.Minute), map[string]string{"animal": "dog", "animals": "giraffes"})

	assert.Nil(t, err)
	assert.NotEmpty(t, out["p1"])
	assert.NotEmpty(t, out["p3"])

	assert.Equal(t, "<Prompt description=\"The task to execute\"><![CDATA[ extract these images data. Make sure they contain dog ]]></Prompt>", out["p3"])

}

func TestRunner_RunDependenciesAndContext(t *testing.T) {
	sessionData, _ := os.ReadFile("test_data/dependant_sessions.yaml")
	mgr := NewSessionManager()
	err := mgr.FromYAML(sessionData)
	assert.Nil(t, err)
	ai := NewDummyAi()
	runner := NewRunner(mgr, resources.NewDummyResourceLoader(), ai, WithSessionWorkers(3))
	out, err := runner.Run(util.NewFragsContext(time.Minute), nil)
	assert.Nil(t, err)
	assert.Contains(t, out["summary"], "<Scope>")
	assert.Contains(t, out["summary"], "animal1")
	_, ok := out["nop"]
	assert.False(t, ok)
}

func TestRunner_ListQueuedPreservesOrder(t *testing.T) {
	mgr := NewSessionManager()
	err := mgr.FromYAML([]byte(`
sessions:
  e: {}
  b: {}
  d: {}
  a: {}
  c: {}
`))
	assert.Nil(t, err)
	runner := NewRunner(mgr, resources.NewDummyResourceLoader(), NewDummyAi())
	runner.SetStatus("d", committedSessionStatus)
	for i := 0; i < 20; i++ {
		assert.Equal(t, []string{"e", "b", "a", "c"}, runner.ListQueued().Order)
	}
}

func TestRunner_LoadSessionResource(t *testing.T) {
	sessionData, _ := os.ReadFile("test_data/session_resources.yaml")
	mgr := NewSessionManager()
	err := mgr.FromYAML(sessionData)
	assert.Nil(t, err)
	ai := NewDummyAi()
	runner := NewRunner(mgr, resources.NewFileResourceLoader("./test_data"), ai, WithSessionWorkers(3))
	runner.dataStructure = util.NewProgMap()
	res, err := runner.loadSessionResources(util.NewFragsContext(time.Minute), "s1", mgr.Sessions.Get("s1"))
	assert.NoError(t, err)
	assert.Equal(t, "stuff.csv", res[0].Identifier)
	assert.Equal(t, util.MediaJson, res[0].MediaType)
	fmt.Println(string(res[0].ByteContent))
	out := make([]any, 0)
	err = json.Unmarshal(res[0].ByteContent, &out)
	assert.Nil(t, err)
	assert.Equal(t, []any{
		map[string]any{"first_name": "john", "last_name": "doe"},
		map[string]any{"first_name": "bill", "last_name": "murray"},
	}, out)
}

func TestRunner_RunAllFunctionCalls(t *testing.T) {
	sessionData, _ := os.ReadFile("test_data/session_resources.yaml")
	mgr := NewSessionManager()
	err := mgr.FromYAML(sessionData)
	assert.Nil(t, err)
	ai := NewDummyAi()
	runner := NewRunner(mgr, resources.NewFileResourceLoader("./test_data"), ai, WithSessionWorkers(3))
	runner.dataStructure = util.NewProgMap()
	fcs := FunctionCallers{
		{
			Name: "f1",
			Func: func(ctx *util.FragsContext, m map[string]any) (any, error) {
				return "val1", nil
			},
			In:  util.Ptr[FunctionCallDestination](VarsFunctionCallDestination),
			Var: util.Ptr("f1"),
		},
		{
			Name: "f2",
			Func: func(ctx *util.FragsContext, m map[string]any) (any, error) {
				return "val2 + " + m["f1"].(string), nil
			},
			Args: map[string]any{"f1": "{{.vars.f1}}"},
			In:   util.Ptr[FunctionCallDestination](VarsFunctionCallDestination),
			Var:  util.Ptr("f2"),
		},
	}
	outVars := make(map[string]any, 0)
	_, err = runner.RunAllFunctionCallers(util.NewFragsContext(time.Minute), fcs, runner.newEvalScope(), outVars)
	assert.NoError(t, err)
	assert.Equal(t, map[string]any{"f1": "val1", "f2": "val2 + val1"}, outVars)
}

func TestRunner_PreCallInDb(t *testing.T) {
	run := func(t *testing.T, db *zealql.Database, tableName *string, global bool) (int, error) {
		calls := 0
		fc := FunctionCallers{{Name: "seed", Var: tableName, In: util.Ptr(DbFunctionCallDestination),
			Func: func(_ *util.FragsContext, _ map[string]any) (any, error) {
				calls++
				return []any{map[string]any{"name": "Alice"}, map[string]any{"name": "Bob"}}, nil
			}}}
		sm := NewSessionManager()
		sm.Sessions = NewSessions()
		s := Session{Prompt: "hello"}
		if global {
			sm.PreCalls = fc
		} else {
			s.PreCalls = fc
		}
		sm.Sessions.Set("s1", s)
		opts := []RunnerOption{}
		if db != nil {
			opts = append(opts, WithInternalDatabase(db))
		}
		r := NewRunner(sm, resources.NewDummyResourceLoader(), NewDummyAi(), opts...)
		_, err := r.Run(util.NewFragsContext(time.Minute), nil)
		return calls, err
	}
	for name, global := range map[string]bool{"session": false, "global": true} {
		t.Run(name, func(t *testing.T) {
			db, err := zealql.NewDatabase()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			_, err = run(t, db, util.Ptr("users"), global)
			require.NoError(t, err)
			rows, err := db.Query("SELECT name FROM users ORDER BY name")
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"name": "Alice"}, {"name": "Bob"}}, rows)

			calls, err := run(t, db, nil, global)
			assert.Error(t, err)
			assert.Zero(t, calls)

			calls, err = run(t, nil, util.Ptr("users"), global)
			assert.Error(t, err)
			assert.Zero(t, calls)
		})
	}
}
