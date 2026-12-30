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
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/fragshq/frags/evaluators"
	"github.com/fragshq/frags/log"
	"github.com/fragshq/frags/schema"
	"github.com/fragshq/frags/util"
	"github.com/fragshq/zealql"
	"github.com/google/uuid"
)

const (
	// receiptSampleRows is the number of rows included in a receipt as an example
	receiptSampleRows = 2
	// receiptSampleMaxBytes is the size above which the example rows are left out of the receipt
	receiptSampleMaxBytes = 2 * 1024
	// callDescriptionMaxBytes is the maximum size of the arguments in the description of a table
	callDescriptionMaxBytes = 1024
)

// arrayOffloadSettings are the settings of the array offload (see WithArrayOffload)
type arrayOffloadSettings struct {
	enabled bool
	// minRows is the minimum number of rows an array must have to be offloaded
	minRows int
	// autoPrePrompt enables the automatic pre-prompt that lets the LLM read the offloaded data the prompt needs
	autoPrePrompt bool
}

// offloadArrays decides whether the result of a function called by the LLM is returned as is, or has its arrays stored
// in the internal database and replaced by receipts the LLM can use to query them. This happens only if:
// * the feature is enabled in the runner (see WithArrayOffload)
// * the runner has an internal database
// * the LLM can query it, meaning that one of the exposed functions has QueriesInternalDb set
// * the called function is not itself a QueriesInternalDb one, or query results would be stored again
// If the result is an array, it is evaluated as a whole. If it is an object, each of its top-level fields is evaluated
// on its own and the others are preserved, so the LLM still sees information such as pagination cursors. Arrays nested
// any deeper are not considered. See offloadArray for what makes an array eligible.
// Args are the arguments the LLM called the function with. Sessions share the database, so they are part of the table
// description, to let any session know where the data comes from.
func (r ResolvedTools) offloadArrays(called ResolvedTool, args map[string]any, result any, runner ExportableRunner) any {
	if _, enabled := runner.ArrayOffload(); !enabled || runner.DB() == nil || called.Function.QueriesInternalDb {
		return result
	}
	queryTool, ok := r.internalDbQueryTool()
	if !ok {
		return result
	}
	description := "result of " + describeCall(called.ExposedName, args)
	object, ok := result.(map[string]any)
	if !ok {
		return offloadArray(called.ExposedName, description, result, queryTool, runner)
	}
	// cloned, as the function may still hold a reference to its result
	out := maps.Clone(object)
	for field, value := range object {
		out[field] = offloadArray(called.ExposedName+"_"+field, fmt.Sprintf("field %q of the %s", field, description), value, queryTool, runner)
	}
	return out
}

// offloadArray stores the data in a new table of the internal database and returns a receipt, if the data is a non-empty
// array of objects with enough rows (see WithArrayOffload). In any other case, or if the data can't be stored, it
// is returned as is. Name identifies the data, and is used to build the table name. Description is the table description.
func offloadArray(name string, description string, data any, queryTool ResolvedTool, runner ExportableRunner) any {
	minRows, _ := runner.ArrayOffload()
	rows, ok := toRows(data)
	if !ok || len(rows) < minRows {
		return data
	}
	// if all the objects are empty there are no columns, so there is no table to create
	if !slices.ContainsFunc(rows, func(row map[string]any) bool { return len(row) > 0 }) {
		return data
	}

	// the name is unique per call: sessions share the database, and rows of different calls must not be mixed
	tableName := strings.ReplaceAll(sanitizeLlmName(name), "-", "_") + "_" + uuid.NewString()[:8]
	table, err := runner.DB().Insert(tableName, rows, zealql.WithDescription(description))
	if err != nil {
		runner.Logger().Warn(log.NewEvent(log.WarningEventType, log.FunctionComponent).
			WithMessage("could not offload array to the internal database, returning it in full").
			WithFunction(name).WithErr(err))
		return data
	}
	runner.Logger().Info(log.NewEvent(log.GenericEventType, log.FunctionComponent).
		WithMessage("array offloaded to the internal database").
		WithFunction(name).WithArg("table", tableName).WithArg("rows", len(rows)))
	if tracker, ok := runner.(*offloadTracker); ok {
		tracker.track(tableName, queryTool)
	}

	return newReceipt(tableName, table.ToSQL(), queryTool.ExposedName, rows)
}

// describeCall returns a readable representation of a function call, such as crm_list_users({"page":1}). Long arguments
// are truncated.
func describeCall(name string, args map[string]any) string {
	if len(args) == 0 {
		return name + "()"
	}
	buf := bytes.Buffer{}
	encoder := json.NewEncoder(&buf)
	// it's meant to be read by an LLM, not placed in a web page
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(args); err != nil {
		return name + "(...)"
	}
	argsString := strings.TrimSpace(buf.String())
	if len(argsString) > callDescriptionMaxBytes {
		// ToValidUTF8 drops the last character, if it was cut in half
		argsString = strings.ToValidUTF8(argsString[:callDescriptionMaxBytes], "") + "..."
	}
	return fmt.Sprintf("%s(%s)", name, argsString)
}

// internalDbQueryTool returns the first exposed function that can query the internal database
func (r ResolvedTools) internalDbQueryTool() (ResolvedTool, bool) {
	i := slices.IndexFunc(r, func(rt ResolvedTool) bool { return rt.Function.QueriesInternalDb })
	if i < 0 {
		return ResolvedTool{}, false
	}
	return r[i], true
}

// toRows returns the data as rows, or false if the data is not a non-empty array containing only objects
func toRows(data any) ([]map[string]any, bool) {
	switch t := data.(type) {
	case []map[string]any:
		return t, len(t) > 0
	case []any:
		rows := make([]map[string]any, 0, len(t))
		for _, item := range t {
			row, ok := item.(map[string]any)
			if !ok {
				return nil, false
			}
			rows = append(rows, row)
		}
		return rows, len(rows) > 0
	}
	return nil, false
}

// newReceipt builds what the LLM receives in place of a stored array
func newReceipt(tableName string, tableSchema string, queryTool string, rows []map[string]any) map[string]any {
	receipt := map[string]any{
		"stored_in_internal_db": true,
		"message": "This array was too large to be returned, so all of its rows were stored in the internal database. " +
			"Use " + queryTool + " to query the table. Prefer aggregations, filters and LIMIT over selecting all rows.",
		"table_name":   tableName,
		"table_schema": tableSchema,
		"row_count":    len(rows),
	}
	sample := rows[:min(receiptSampleRows, len(rows))]
	if sampleBytes, err := json.Marshal(sample); err == nil && len(sampleBytes) <= receiptSampleMaxBytes {
		receipt["sample_rows"] = sample
	}
	return receipt
}

// offloadTracker is a runner that remembers the arrays offloaded by the function calls that went through it. The runner is
// shared by all the sessions, which may run in parallel, so each session iteration uses its own tracker.
type offloadTracker struct {
	ExportableRunner
	mutex     sync.Mutex
	tables    []string
	queryTool *ResolvedTool
}

// track records the table an array was offloaded to, and the function that can query it
func (t *offloadTracker) track(table string, queryTool ResolvedTool) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.tables = append(t.tables, table)
	t.queryTool = &queryTool
}

// offloaded returns the function that can query the offloaded arrays, or false if no array was offloaded
func (t *offloadTracker) offloaded() (ResolvedTool, bool) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	if t.queryTool == nil {
		return ResolvedTool{}, false
	}
	return *t.queryTool, true
}

// dropTables removes the tables of the offloaded arrays from the internal database. Only the conversation that received
// the receipts knows about them, so nothing can rely on them once it's over: they would only take up memory, and confuse
// the LLM when other sessions list the tables. Any other table, such as those created by pre-calls or by the LLM itself,
// is preserved. Failing to drop a table has no effect on the results, so it's logged and otherwise ignored.
func (t *offloadTracker) dropTables() {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	for _, table := range t.tables {
		if err := t.DB().Drop(table); err != nil {
			t.Logger().Warn(log.NewEvent(log.WarningEventType, log.FunctionComponent).
				WithMessage("could not drop the table of an offloaded array").WithArg("table", table).WithErr(err))
		}
	}
	t.tables = nil
	t.queryTool = nil
}

// runOffloadPrePrompt runs the automatic pre-prompt of the array offload (see WithArrayOffload), in which the LLM reads
// the offloaded data the prompt needs, as the prompt has no access to tools. The only available tool is the one that
// queries the internal database. It does nothing if the automatic pre-prompt is disabled, if no array was offloaded in
// this session iteration, or if the session has no prompt.
func (r *Runner) runOffloadPrePrompt(ctx *util.FragsContext, ai Ai, sessionID string, session Session, iteratorIdx int,
	scope evaluators.EvalScope, offloads *offloadTracker) error {
	queryTool, offloaded := offloads.offloaded()
	if !r.arrayOffload.autoPrePrompt || !offloaded {
		return nil
	}
	prompt, err := session.RenderPrompt(scope)
	if err != nil {
		r.logger.Err(log.NewEvent(log.ErrorEventType, log.PrePromptComponent).
			WithMessage("failed to render prompt for the array offload pre-prompt").WithErr(err).
			WithSession(sessionID).WithIteration(iteratorIdx))
		return err
	}
	if prompt == "" {
		return nil
	}
	// not having a schema is fine: it's either a plan or a session without structured output
	var sessionSchema *schema.Schema
	if r.sessionManager.Schema != nil {
		sessionSchema, _ = r.sessionManager.Schema.GetSession(sessionID)
	}
	tools := ToolDefinitions{{
		Name:        queryTool.Function.QualifiedName(),
		Type:        ToolTypeFunction,
		Description: queryTool.Description,
		InputSchema: queryTool.Schema,
	}}
	r.logger.Info(log.NewEvent(log.StartEventType, log.PrePromptComponent).WithMessage("array offload pre-prompt").
		WithSession(sessionID).WithIteration(iteratorIdx))
	if err := util.Retry(ctx, session.Attempts, func() error {
		_, err := ai.Ask(ctx, offloadPrePrompt(prompt, sessionSchema, queryTool.ExposedName), nil, tools, offloads)
		return err
	}); err != nil {
		r.logger.Err(log.NewEvent(log.ErrorEventType, log.PrePromptComponent).
			WithMessage("error asking array offload pre-prompt").WithErr(err).WithSession(sessionID).
			WithIteration(iteratorIdx))
		return err
	}
	r.logger.Info(log.NewEvent(log.EndEventType, log.PrePromptComponent).WithMessage("array offload pre-prompt").
		WithSession(sessionID).WithIteration(iteratorIdx))
	return nil
}

// offloadPrePrompt builds the text of the automatic pre-prompt of the array offload. Both the prompt and the schema are
// needed: the schema tells the fields of the output, but the prompt may be generic, and it may also require data that is
// not part of the output, such as a date to filter on. The schema may be nil.
// The schema is provided as a list of fields, and not as a JSON schema, because this step only has to read data: showing
// the format of the output could lead the LLM to produce it right away.
func offloadPrePrompt(prompt string, sessionSchema *schema.Schema, queryTool string) string {
	sb := strings.Builder{}
	sb.WriteString("Some of the data you retrieved is stored in the internal database. The next step will see everything " +
		"in this conversation, including the query results you already received, but it will NOT have access to the " +
		"database.\n\n")
	sb.WriteString("The next step will be:\n<next_step>\n" + prompt + "\n</next_step>\n\n")
	if fields := sessionSchema.Outline(); fields != "" {
		sb.WriteString("The next step will need this information:\n" + fields + "\n\n")
	}
	// The check comes first, or LLMs query again what the pre-prompts have already read, sometimes without the filters.
	// On the other hand, they tend to consider the data as read because it's in the database, or because they wrote down
	// the query without running it, so the text is strict about what counts as read.
	sb.WriteString("Do NOT perform the next step now. Your only task is to make sure that the values it needs are in this " +
		"conversation:\n" +
		"1. Check the query results you already received. A value counts as read only if it appears in the result of a " +
		"call, even under a different name. Being available in the database is not enough, and the sample rows of a " +
		"table do not count, as the other rows may have different values.\n" +
		"2. If the values of all the needed information were already read for all the relevant rows, do NOT query them " +
		"again: reply DONE.\n" +
		"3. Otherwise, call " + queryTool + " to read what is missing, only for the relevant rows: if you already " +
		"filtered the data, apply the same filters. Writing a query in your reply is not enough, you need to make the " +
		"call. Then, reply DONE.")
	return sb.String()
}
