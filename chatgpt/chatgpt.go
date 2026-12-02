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

package chatgpt

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"time"

	"github.com/avast/retry-go/v5"
	"github.com/fragshq/frags"
	"github.com/fragshq/frags/log"
	"github.com/fragshq/frags/resources"
	"github.com/fragshq/frags/schema"
	"github.com/fragshq/frags/util"
)

const defaultModel = "gpt-5"
const engine = "chatgpt"

// supported authentication modes
const (
	// AuthModeOpenAI sends the API key as "Authorization: Bearer <key>". This is the default.
	AuthModeOpenAI = "openai"
	// AuthModeAzure sends the API key as "api-key: <key>", as expected by Azure OpenAI.
	AuthModeAzure = "azure"
)

type Ai struct {
	apiKey       string
	baseURL      string
	httpClient   *HttpClient
	systemPrompt string
	config       Config
	content      Messages
	Functions    frags.ExternalFunctions
}
type Config struct {
	Model         string        `yaml:"model" json:"model"`
	Attempts      int           `yaml:"attempts" json:"attempts"`
	RetryDelay    time.Duration `yaml:"retryDelay" json:"retryDelay"`
	ThinkingLevel *string       `yaml:"thinkingLevel" json:"thinkingLevel"`
	// AuthMode selects how the API key is sent: AuthModeOpenAI (default) or AuthModeAzure
	AuthMode string `yaml:"authMode" json:"authMode"`
}

func DefaultConfig() Config {
	return Config{
		Model:      defaultModel,
		Attempts:   3,
		RetryDelay: 2 * time.Second,
	}
}

func (d *Ai) SetSystemPrompt(prompt string) {
	d.systemPrompt = prompt
}

func NewAI(baseURL string, apiKey string, config Config) *Ai {
	return &Ai{
		apiKey:     apiKey,
		baseURL:    baseURL,
		config:     config,
		content:    make([]Message, 0),
		Functions:  frags.ExternalFunctions{},
		httpClient: NewHttpClient(baseURL, apiKey, config.AuthMode),
	}
}

// New creates a new Ai instance and returns it
func (d *Ai) New() frags.Ai {
	return &Ai{
		httpClient:   d.httpClient,
		baseURL:      d.baseURL,
		apiKey:       d.apiKey,
		content:      make([]Message, 0),
		Functions:    d.Functions,
		config:       d.config,
		systemPrompt: d.systemPrompt,
	}
}

func (d *Ai) Ask(ctx *util.FragsContext, text string, sx *schema.Schema, tools frags.ToolDefinitions,
	runner frags.ExportableRunner, rx ...resources.ResourceData) ([]byte, error) {
	if len(text) == 0 {
		if sx == nil && len(d.content) > 0 {
			var sb strings.Builder
			for _, part := range d.content.Last().Content {
				sb.WriteString(part.Text)
			}
			return []byte(sb.String()), nil
		}
		return nil, nil
	}

	chatGptTools, resolved, err := d.configureTools(tools)
	if err != nil {
		return nil, err
	}
	runner.Logger().Debug(log.NewEvent(log.GenericEventType, log.AiComponent).WithEngine(engine).WithMessage("configured tools").WithContent(tools))
	msg := NewUserMessage(text)
	for _, r := range rx {
		switch r.MediaType {
		case util.MediaText:
			// text resources are attached to the message itself, as plain text
			msg.Content.InsertTextPart(fmt.Sprintf("=== %s === \n%s\n ===\n", r.Identifier, string(r.ByteContent)))
		default:
			// binary resources travel inline in the request, as base64 data URLs. Images must use input_image,
			// everything else (PDFs, office documents...) uses input_file
			if strings.HasPrefix(r.MediaType, "image/") {
				msg.Content.InsertImagePart(r.MediaType, r.ByteContent)
			} else {
				msg.Content.InsertFilePart(filepath.Base(r.Identifier), r.MediaType, r.ByteContent)
			}
		}
	}
	d.content = append(d.content, msg)
	keepGoing := true
	out := ""
	counter := 0
	for keepGoing {
		counter++
		if counter >= 10 {
			return nil, errors.New("loop detected. Too many iterations")
		}

		runner.Logger().Debug(log.NewEvent(log.StartEventType, log.AiComponent).WithMessage("generating content").WithContent(d.content[len(d.content)-1]).WithEngine(engine))
		req := NewResponseRequest(d.config.Model, d.content, d.systemPrompt, chatGptTools, sx)
		if d.config.ThinkingLevel != nil {
			req.Reasoning = &ReasoningConfig{
				Effort: *d.config.ThinkingLevel,
			}
		}

		var response Response
		if d.config.Attempts <= 0 {
			d.config.Attempts = 1
		}

		if err = retry.New(retry.Attempts(uint(d.config.Attempts)), retry.Delay(d.config.RetryDelay), retry.Context(ctx),
			retry.DelayType(retry.BackOffDelay), retry.RetryIf(func(err error) bool {
				errStr := err.Error()
				if strings.Contains(errStr, "429") || strings.Contains(errStr, "500") || strings.Contains(errStr, "502") || strings.Contains(errStr, "503") || strings.Contains(errStr, "504") || strings.Contains(errStr, "timeout") {
					return true
				}
				var netErr net.Error
				if errors.As(err, &netErr) {
					return true
				}
				return false
			}), retry.OnRetry(func(attempt uint, err error) {
				runner.Logger().Info(log.NewEvent(log.GenericEventType, log.AiComponent).WithMessage("ChatGPT infrastructure is overloaded, retrying...").WithEngine(engine).WithErr(err).WithIteration(int(attempt)))
			})).Do(func() error {
			response, err = d.httpClient.PostResponses(ctx, req)
			return err
		}); err != nil {
			return nil, err
		}

		for _, item := range response.Output {
			d.content = append(d.content, item)
		}
		if response.HasFunctionCalls() {
			if err := d.handleFunctionCalls(ctx, response, resolved, runner); err != nil {
				return nil, err
			}
		} else {
			content := response.Output.Last().Content
			runner.Logger().Debug(log.NewEvent(log.EndEventType, log.AiComponent).WithMessage("generated content").WithContent(content).WithEngine(engine))
			out = content.First().Text
			keepGoing = false
			if strings.Contains(out, "[FATAL]") {
				err = errors.New(out)
			}
		}

	}
	return []byte(out), err
}

func (d *Ai) configureTools(tools frags.ToolDefinitions) ([]ChatGptTool, frags.ResolvedTools, error) {
	resolved, err := tools.Resolve(d.Functions)
	if err != nil {
		return nil, nil, err
	}
	oaTools := make([]ChatGptTool, 0)
	for _, rt := range resolved {
		// a nil *schema.Schema inside the `any` field would not be omitted and would serialize as
		// "parameters": null, so tools without arguments get an explicit empty object schema
		var parameters any = map[string]any{"type": "object", "properties": map[string]any{}}
		if rt.Schema != nil {
			parameters = rt.Schema
		}
		oaTools = append(oaTools, ChatGptTool{
			Type:        PartTypeFunction,
			Name:        rt.ExposedName,
			Description: rt.Description,
			Parameters:  parameters,
		})
	}
	if tools.HasType(frags.ToolTypeInternetSearch) {
		oaTools = append(oaTools, ChatGptTool{
			Type: "web_search",
		})
	}
	return oaTools, resolved, nil
}

func (d *Ai) SetFunctions(functions frags.ExternalFunctions) {
	d.Functions = functions
}

type FunctionResponseMap map[string]any

func NewFunctionResponseMap(data any, err error) FunctionResponseMap {
	res := FunctionResponseMap{
		"output": data,
	}
	if err != nil {
		res["error"] = err.Error()
	}
	res["system_guidance"] = `
* in case of success, ignore this guidance
* if recoverable failure, retry function calling MAX 3 times per function, adjusting the parameters as necessary.
* if the error is deemed not solvable, not recoverable or we hit the 3rd attempt, respond with the failure reasons, preceded by the flag [FATAL]`
	return res
}

func (d *Ai) handleFunctionCalls(ctx *util.FragsContext, responseMessage Response, resolved frags.ResolvedTools, runner frags.ExportableRunner) error {
	for _, fc := range responseMessage.FunctionCalls() {
		res, err := resolved.Run(ctx, fc.Name, fc.Arguments.GetMap(), runner)
		data, _ := json.Marshal(NewFunctionResponseMap(res, err))

		d.content = append(d.content, Message{
			Type:   PartTypeFunctionCallOutput,
			CallID: fc.CallID,
			Output: string(data),
		})
	}
	return nil
}

func (d *Ai) RunFunction(ctx *util.FragsContext, functionCall frags.FunctionCaller, runner frags.ExportableRunner) (any, error) {
	return runner.RunFunction(ctx, functionCall.Name, functionCall.Args)
}
