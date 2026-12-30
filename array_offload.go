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

	"github.com/fragshq/frags/log"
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
	if !runner.ArrayOffload() || runner.DB() == nil || called.Function.QueriesInternalDb {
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
// array of objects with enough rows (see WithArrayOffloadMinRows). In any other case, or if the data can't be stored, it
// is returned as is. Name identifies the data, and is used to build the table name. Description is the table description.
func offloadArray(name string, description string, data any, queryTool ResolvedTool, runner ExportableRunner) any {
	rows, ok := toRows(data)
	if !ok || len(rows) < runner.ArrayOffloadMinRows() {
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
