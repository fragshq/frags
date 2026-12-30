/*
 * Copyright (C) 2026 Simone Pezzano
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

package main

import (
	"os"
	"strings"

	"github.com/fragshq/frags"
	"github.com/fragshq/frags/evaluators"
	"github.com/fragshq/frags/log"
	"github.com/fragshq/frags/resources"
	"github.com/fragshq/frags/scriptengines"
	"github.com/fragshq/frags/util"
	"github.com/fragshq/fragsfunctions/data"
	"github.com/fragshq/zealql"
	"github.com/samber/lo"
)

// execute executes the plan using the specified parameters
func execute(ctx *util.FragsContext, sm frags.SessionManager, paramsMap map[string]any, toolConfig ExtendedToolsConfig,
	rl resources.ResourceLoader, logger *log.StreamerLogger) (util.ProgMap, error) {
	// parameters can only be strings via CLI, so we tell the parameter validator to enable loose type checking,
	// that is, if a string contains a number, it will be parsed as a number if the schema expects it
	sm.Parameters.SetLooseType(true)

	// global vars can reference environment variables, as long as the environment variable has the FRAGS_ prefix.
	//Here's where we render global vars in case there's a reference to an env var.
	if env, err := sliceToMap(lo.Filter(os.Environ(), func(item string, index int) bool {
		return strings.HasPrefix(item, "FRAGS_")
	}), true); err != nil {
		return nil, err
	} else if len(env) > 0 {
		sm.Vars, err = evaluators.EvaluateMapValues(sm.Vars, evaluators.NewEvalScope().WithParams(paramsMap).WithVars(env))
	}

	ai, err := initAi()
	if err != nil {
		return nil, err
	}
	// only the tools the plan requires are connected, so unrelated tools in tools.json can't clash with them
	mcpTools, _, definitions, functions, err := connectMcpAndCollections(ctx, toolConfig.ScopedTo(sm.RequiredTools), logger)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = mcpTools.Close()
	}()
	db, err := zealql.NewDatabase()
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = db.Close()
	}()
	zealCollection := data.New(db)
	functions = functions.WithFunctions(zealCollection.AsFunctions())
	// the data collection is always available, so plans can `require collection data` like any other collection
	definitions = append(definitions, frags.ToolDefinition{Name: zealCollection.Name(), Type: frags.ToolTypeCollection})

	ai.SetFunctions(functions)
	logger.Info(log.NewEvent(log.GenericEventType, log.RunnerComponent).WithMessage("available functions").WithArg("functions", functions.String()))

	workers := cfg.ParallelWorkers
	if workers <= 0 {
		workers = 1
	}

	runner := frags.NewRunner(
		sm,
		rl,
		ai,
		frags.WithSessionWorkers(workers),
		frags.WithLogger(logger),
		frags.WithScriptEngine(scriptengines.NewJavascriptScriptingEngine()),
		frags.WithExternalFunctions(functions),
		frags.WithToolsDefinitions(definitions),
		frags.WithInternalDatabase(db),
		frags.WithArrayOffload(),
		frags.WithArrayOffloadMinRows(5),
	)
	// execute
	return runner.Run(ctx, paramsMap)

}
