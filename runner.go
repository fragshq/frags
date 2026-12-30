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
	"log/slog"
	"math"
	"os"
	"regexp"
	"sync"
	"time"

	"github.com/avast/retry-go/v5"
	"github.com/fragshq/frags/evaluators"
	"github.com/fragshq/frags/log"
	"github.com/fragshq/frags/resources"
	"github.com/fragshq/frags/schema"
	"github.com/fragshq/frags/scoper"
	"github.com/fragshq/frags/util"
	"github.com/fragshq/zealql"
	"github.com/go-playground/validator/v10"
)

type ExportableRunner interface {
	Transformers() *Transformers
	RunFunction(ctx *util.FragsContext, name string, args map[string]any) (any, error)
	ScriptEngine() ScriptEngine
	Logger() *log.StreamerLogger
	DB() *zealql.Database
	ArrayOffload() (minRows int, enabled bool)
}

// Runner is a struct that runs a session manager.
type Runner struct {
	sessionManager    SessionManager
	status            *SafeMap[string, SessionStatus]
	resourceLoader    resources.ResourceLoader
	ai                Ai
	dataStructure     util.ProgMap
	params            any
	marshalingMutex   sync.Mutex
	statusMutex       sync.Mutex
	sessionChan       chan sessionTask
	sessionWorkers    int
	wg                sync.WaitGroup
	running           bool
	logger            *log.StreamerLogger
	scriptEngine      ScriptEngine
	kFormat           bool
	vars              evaluators.Vars
	ExternalFunctions ExternalFunctions
	ToolsDefinitions  ToolDefinitions
	db                *zealql.Database
	arrayOffload      arrayOffloadSettings
}

// SessionStatus is the status of a session.
type SessionStatus string

// Session statuses.
const (
	queuedSessionStatus    = SessionStatus("queued")
	committedSessionStatus = SessionStatus("committed")
	runningSessionStatus   = SessionStatus("running")
	finishedSessionStatus  = SessionStatus("finished")
	failedSessionStatus    = SessionStatus("failed")
	noOpSessionStatus      = SessionStatus("noop")
)

const (
	maxIteratorKey = "__max_iterator"
)

var (
	MaxIteratorDefault = 15
	MaxIteratorLimit   = 100
)

// DefaultArrayOffloadMinRows is the default minimum number of rows an array must have to be offloaded to the internal
// database (see WithArrayOffload).
const DefaultArrayOffloadMinRows = 20

// sessionTask is a message to run a session.
type sessionTask struct {
	id      string
	session Session
	timeout time.Duration
}

// RunnerOptions are options for the runner.
type RunnerOptions struct {
	sessionWorkers    int
	logger            *log.StreamerLogger
	kFormat           bool
	scriptEngine      ScriptEngine
	externalFunctions ExternalFunctions
	toolsDefinitions  ToolDefinitions
	db                *zealql.Database
	arrayOffload      arrayOffloadSettings
}

// RunnerOption is an option for the runner.
type RunnerOption func(*RunnerOptions)

// WithLogger sets the logger for the runner.
func WithLogger(logger *log.StreamerLogger) RunnerOption {
	return func(o *RunnerOptions) {
		o.logger = logger
	}
}

// WithSessionWorkers sets the number of workers for the runner.
func WithSessionWorkers(sessionWorkers int) RunnerOption {
	return func(o *RunnerOptions) {
		o.sessionWorkers = sessionWorkers
	}
}

func WithScriptEngine(scriptEngine ScriptEngine) RunnerOption {
	return func(o *RunnerOptions) {
		o.scriptEngine = scriptEngine
	}
}

func WithExternalFunctions(externalFunctions ExternalFunctions) RunnerOption {
	return func(o *RunnerOptions) {
		o.externalFunctions = externalFunctions
	}
}

func WithToolsDefinitions(toolsDefinitions ToolDefinitions) RunnerOption {
	return func(o *RunnerOptions) {
		o.toolsDefinitions = toolsDefinitions
	}
}

func WithInternalDatabase(db *zealql.Database) RunnerOption {
	return func(o *RunnerOptions) {
		o.db = db
	}
}

// WithArrayOffload enables array offload: when a function called by the LLM returns an array of objects with at least
// minRows rows, the array is stored in the internal database, and the LLM receives a receipt it can use to query the
// data. Disabled by default. It requires an internal database (see WithInternalDatabase), and only applies when the LLM
// has access to a function that can query it (see ExternalFunction.QueriesInternalDb).
//
// If minRows is zero or negative, DefaultArrayOffloadMinRows is used. Rows are counted, rather than bytes, because
// querying the data is only useful when there are rows to filter, sort or aggregate: a few large elements would be read
// in full anyway.
//
// The tables of the offloaded arrays are temporary: they are dropped when the pre-prompts of the session iteration are
// over. To share data across sessions, store it in the internal database with a pre-call.
//
// Only pre-prompts have access to tools, so the prompt can't query the offloaded data: it can only rely on what the
// pre-prompts have read. If they did not read everything the prompt needs, the LLM may make up the missing values.
// When autoPrePrompt is true, sessions in which an array was offloaded run an additional pre-prompt, right before the
// prompt, asking the LLM to read any missing data the prompt and the session schema need. This costs at least one more
// LLM request, only in those sessions. It greatly reduces the risk, but the most reliable solution is for the plan's
// pre-prompts to explicitly mention the data the prompt needs. When false, that is the only safeguard.
func WithArrayOffload(minRows int, autoPrePrompt bool) RunnerOption {
	if minRows <= 0 {
		minRows = DefaultArrayOffloadMinRows
	}
	return func(o *RunnerOptions) {
		o.arrayOffload = arrayOffloadSettings{enabled: true, minRows: minRows, autoPrePrompt: autoPrePrompt}
	}
}

// NewRunner creates a new runner.
func NewRunner(sessionManager SessionManager, resourceLoader resources.ResourceLoader, ai Ai, options ...RunnerOption) Runner {
	opts := RunnerOptions{
		sessionWorkers: 1,
		logger: log.NewStreamerLogger(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
			Level: slog.LevelDebug,
		})), nil, log.DebugChannelLevel),
	}
	for _, opt := range options {
		opt(&opts)
	}
	status := NewSafeMap[string, SessionStatus]()
	for k, _ := range sessionManager.Sessions.Iter() {
		status.Store(k, queuedSessionStatus)
	}
	return Runner{
		sessionManager:    sessionManager,
		status:            status,
		resourceLoader:    resourceLoader,
		ai:                ai,
		marshalingMutex:   sync.Mutex{},
		statusMutex:       sync.Mutex{},
		sessionWorkers:    opts.sessionWorkers,
		logger:            opts.logger,
		kFormat:           opts.kFormat,
		scriptEngine:      opts.scriptEngine,
		ExternalFunctions: opts.externalFunctions,
		ToolsDefinitions:  opts.toolsDefinitions,
		vars:              initVars(),
		db:                opts.db,
		arrayOffload:      opts.arrayOffload,
	}
}

func initVars() evaluators.Vars {
	vars := make(evaluators.Vars)
	vars[maxIteratorKey] = MaxIteratorDefault
	return vars
}

func (r *Runner) maxIteratorOK(cnt int) bool {
	v := 0
	switch n := r.vars[maxIteratorKey].(type) {
	case int:
		v = n
	case float64:
		if n == math.Trunc(n) {
			v = int(n)
		}
	}
	if v == 0 {
		v = MaxIteratorDefault
	}
	return cnt < v && cnt < MaxIteratorLimit
}

// Run runs the runner against an optional collection fo parameters
func (r *Runner) Run(ctx *util.FragsContext, params any) (util.ProgMap, error) {
	// you cannot invoke Run if an existing Run is in progress
	if r.running {
		return nil, errors.New("this frags instance is running")
	}
	r.running = true
	defer func() {
		r.running = false
	}()

	if err := validator.New().Struct(r.sessionManager); err != nil {
		return nil, err
	}
	r.params = params

	// checking whether the plan has input parameters required and comparing with the input params
	if err := r.checkParametersRequirements(); err != nil {
		return nil, err
	}
	// checking whether the plan has tools required and comparing them with the tools definitions
	if err := r.checkToolsRequirements(); err != nil {
		return nil, err
	}
	// initializing the session channel. This is where session tasks will be dispatched
	r.sessionChan = make(chan sessionTask)
	defer func() {
		close(r.sessionChan)
	}()

	// sessionManager vars are copied to the runner
	r.vars.Apply(r.sessionManager.Vars)

	// the dataStructure is instantiated. This is a more complex task than it seems, with generics
	r.dataStructure = util.NewProgMap()

	// we resolve all the $refs
	if err := r.sessionManager.Schema.Resolve(r.sessionManager.Components.Schemas); err != nil {
		return r.dataStructure, errors.New("failed to resolve schema")
	}

	// if the system prompt is available, it evaluates it and set it to the AI
	if r.sessionManager.SystemPrompt != nil {
		systemPrompt, err := evaluators.EvaluateTemplate(*r.sessionManager.SystemPrompt, r.newEvalScope())
		if err != nil {
			return nil, err
		}
		r.ai.SetSystemPrompt(systemPrompt)
	}

	// start all workers
	for i := 0; i < r.sessionWorkers; i++ {
		r.logger.Debug(log.NewEvent(log.StartEventType, log.WorkerComponent).WithIteration(i))
		go r.runSessionWorker(ctx, i)
	}

	// run all functions global preCall functions
	if _, err := r.RunAllFunctionCallers(ctx, r.sessionManager.PreCalls, r.newEvalScope(), r.vars); err != nil {
		return r.dataStructure, err
	}

	// as long as all sessions have not reached a terminal state, keep scanning sessions
	for !r.IsCompleted() {
		// if the scan fails, we return the error and stop scanning. This will end the program
		if err := r.scanSessions(ctx); err != nil {
			r.logger.Err(log.NewEvent(log.ErrorEventType, log.RunnerComponent).WithMessage("failed to scan sessions").WithErr(err))
			return r.dataStructure, err
		}
	}
	r.running = false
	if failedSessions := r.ListFailedSessions(); len(failedSessions) > 0 {
		return r.dataStructure, util.SessionsFailedError{FailedSessions: failedSessions, Err: ctx.Err()}
	}
	return r.dataStructure, nil
}
func (r *Runner) checkParametersRequirements() error {
	if r.sessionManager.Parameters == nil || len(r.sessionManager.Parameters.Parameters) == 0 {
		return nil
	}
	return r.sessionManager.Parameters.Validate(r.params)
}

func (r *Runner) checkToolsRequirements() error {
	if r.sessionManager.RequiredTools != nil {
		return r.sessionManager.RequiredTools.Check(r.ToolsDefinitions)
	}
	return nil
}

// scanSessions keeps scanning sessions until completion, sending tasks to workers and orchestrating priority and
// concurrency
func (r *Runner) scanSessions(ctx *util.FragsContext) error {
	r.wg = sync.WaitGroup{}
	// listing all the sessions still in queued state
	for k, s := range r.ListQueued().Iter() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		depCheck, err := r.CheckDependencies(s.DependsOn)
		if err != nil {
			return err
		}
		switch depCheck {
		// if the dependency check fails, it means that RIGHT NOW, we cannot start this session, but we may later
		case DependencyCheckFailed:
			continue
		// if the dependency check results as unsolvable, it means that we will never be able to start this session.
		// A dependency is unsolvable in 2 different scenarios
		// * The dependency is a session that has failed or won't run because of its dependencies
		// * The dependency is an expression that fails
		// We mark it as no-op, which is a terminal state for the session, and we move on.
		case DependencyCheckUnsolvable:
			r.SetStatus(k, noOpSessionStatus)
			continue
		}
		// our parallelism has a layered approach. Every run of scanSessions is a layer, and we will wait for the whole
		// layer to complete before moving on to the next layer.
		r.wg.Add(1)
		r.logger.Debug(log.NewEvent(log.GenericEventType, log.RunnerComponent).
			WithMessage("sending message to workers for session").WithSession(k))
		timeout := util.ParseDurationOrDefault(s.Timeout, 10*time.Minute)
		r.SetStatus(k, committedSessionStatus)
		// sending the message to the workers. If all workers are busy, we'll hang here for a while, until a worker
		// is free, so we can complete this layer
		r.sessionChan <- sessionTask{
			id:      k,
			session: s,
			timeout: timeout,
		}
	}
	r.wg.Wait()
	return nil
}

// runSession runs a session.
func (r *Runner) runSession(ctx *util.FragsContext, sessionID string, session Session) error {
	if session.Vars == nil {
		session.Vars = make(map[string]any)
	}
	if session.Attempts <= 0 {
		session.Attempts = 1
	}
	// localVars will collect the variables as they get computed in the course of the session.
	localVars := evaluators.Vars{}
	// first off, the session vars
	localVars.Apply(session.Vars)

	// load all the referenced resources
	sessionResources, err := r.loadSessionResources(ctx, sessionID, session)
	if err != nil {
		return err
	}
	// for all the resources that are destined to be loaded into memory, we get them and set them into localVars
	localVars.Apply(r.resourcesDataToVars(sessionResources.FilterVarResourcesData()))

	// for all the resources that are destined to be loaded into the AI, we remove the others and keep them for later use
	aiResources := sessionResources.FilterAiResources()

	// we initialize the iterator to 1 element in case there's no iterator configured. In this way we make sure we're
	// processing the session at least once.
	iterator := make([]any, 1)

	if session.IterateOn != nil {
		// if there's an iterator, we need to evaluate iterator expression into an array. If it doesn't evaluate to an
		// array, the plan is broken and we return.
		if iterator, err = evaluators.EvaluateArrayExpression(*session.IterateOn, r.newEvalScope().WithVars(localVars)); err != nil {
			return err
		}
	}

	for itIdx, it := range iterator {
		if !r.maxIteratorOK(itIdx) {
			r.logger.Info(log.NewEvent(log.WarningEventType, log.SessionComponent).
				WithMessage("iterator limiter triggered").WithSession(sessionID).WithIteration(itIdx))
			break
		}
		r.logger.Info(log.NewEvent(log.InProgressEventType, log.ComputeUnitComponent).WithSession(sessionID).WithIteration(itIdx).WithMessage("compute unit in progress"))
		// here we're creating a new instance of the AI for this session, so it has no state.
		ai := r.ai.New()

		// we take a reference of AI resources. This is useful because we may empty the local collection as we don't
		// want the resources to be loaded into the AI context more than once. For example, if we have a prePrompt,
		// that will load the resources and the prompt will not. If we only have a prompt, then ONLY the first phase
		// will load the resources, and the rest will use them from the AI context.
		localResources := aiResources

		// run all the pre-calls with CONTEXT as destination and set the results to the context
		aiContext, err := r.RunAllFunctionCallers(ctx, session.PreCalls, r.newEvalScope().WithVars(localVars).WithIterator(it).WithDB(r.db), localVars)
		if err != nil {
			return err
		}
		scope := r.newEvalScope().WithVars(localVars).WithIterator(it)
		if session.HasPrePrompt() {
			// these are the resources that will be loaded into the AI context by the first prePrompt.
			ppResources := append(localResources, sessionResources.FilterPrePromptResources()...)
			// we reset localResources because they've already been introduced in the context by the first prePrompt.
			// The prompt would need to include them only if the prePrompt was not present.
			localResources = make(resources.ResourceDataItems, 0)
			// the LLM calls the tools through this runner, so it's where we find out whether any array was offloaded
			// during the pre-prompts of this very iteration.
			offloads := &offloadTracker{ExportableRunner: r}
			err := r.runPrePrompts(ctx, ai, sessionID, session, itIdx, scope, aiContext, ppResources, offloads)
			if err == nil {
				err = r.runOffloadPrePrompt(ctx, ai, sessionID, session, itIdx, scope, offloads)
			}
			// the prompt has no access to tools, so from here on nothing can query the offloaded arrays
			offloads.dropTables()
			if err != nil {
				return err
			}
		}
		pResources := append(localResources, sessionResources.FilterPromptResources()...)
		if err := r.runPrompt(ctx, ai, sessionID, session, itIdx, scope, aiContext, pResources); err != nil {
			return err
		}
	}
	return nil
}

// ListQueued returns a list of queued sessions
func (r *Runner) ListQueued() Sessions {
	sessions := NewSessions()
	// iterating over the session manager's sessions (rather than the status map) preserves declaration order
	for k, s := range r.sessionManager.Sessions.Iter() {
		if status, ok := r.status.Load(k); ok && status == queuedSessionStatus {
			sessions.Set(k, s)
		}
	}
	return sessions
}

func (r *Runner) runPrePrompts(ctx *util.FragsContext, ai Ai, sessionID string, session Session, iteratorIdx int,
	scope evaluators.EvalScope, preCallContext *scoper.KnowledgeNode, resources resources.ResourceDataItems,
	toolsRunner ExportableRunner) error {
	r.logger.Info(log.NewEvent(log.StartEventType, log.PrePromptComponent).WithSession(sessionID).WithIteration(iteratorIdx))
	// a PrePrompt is a special prompt that runs before the first phase of the session, if present. This kind
	// of prompt does not convert to structured data (doesn't have a schema), and its sole purpose is to enrich
	// the context of the session.
	prePrompts, err := session.RenderPrePrompts(scope)
	if err != nil {
		r.logger.Info(log.NewEvent(log.ErrorEventType, log.PrePromptComponent).
			WithMessage("failed to render pre-prompt").WithErr(err).WithSession(sessionID).WithIteration(iteratorIdx))
		return err
	}
	// the FIRST prePrompt carries all the contextualization payload, so we add whatever needs to go here.
	prePrompt, err := r.contextualizePrompt(prePrompts[0], preCallContext, session, scope)
	if err != nil {
		r.logger.Err(log.NewEvent(log.ErrorEventType, log.PrePromptComponent).
			WithMessage("failed to contextualize pre-prompt").WithErr(err).WithSession(sessionID).WithIteration(iteratorIdx))
		return err
	}
	// finally we ask the AI for the FIRST prePrompt's response. Notice that the prePrompt is getting the tools.
	if err = util.Retry(ctx, session.Attempts, func() error {
		tools := ToolDefinitions{}
		tools = append(tools, session.Tools...)
		_, err := ai.Ask(ctx, prePrompt, nil, tools, toolsRunner, resources...)
		if err != nil {
			r.logger.Err(log.NewEvent(log.ErrorEventType, log.PrePromptComponent).WithMessage("error asking pre-prompt").
				WithSession(sessionID).WithErr(err).WithIteration(iteratorIdx))
		}
		return err
	}); err != nil {
		r.logger.Err(log.NewEvent(log.ErrorEventType, log.PrePromptComponent).WithMessage("error asking pre-prompt").
			WithSession(sessionID).WithErr(err).WithIteration(iteratorIdx))
		return err
	}

	// we run the remaining prePrompts, if any.
	for _, pp := range prePrompts[1:] {
		if err = util.Retry(ctx, session.Attempts, func() error {
			_, err := ai.Ask(ctx, pp, nil, session.Tools, toolsRunner, resources...)
			if err != nil {
				r.logger.Err(log.NewEvent(log.ErrorEventType, log.PrePromptComponent).
					WithMessage("error asking pre-prompt").WithSession(sessionID).WithErr(err).
					WithIteration(iteratorIdx))
			}
			return err
		}); err != nil {
			r.logger.Err(log.NewEvent(log.ErrorEventType, log.PrePromptComponent).WithMessage("error asking pre-prompt").
				WithSession(sessionID).WithErr(err).WithIteration(iteratorIdx))
			return err
		}
	}
	r.logger.Info(log.NewEvent(log.EndEventType, log.PrePromptComponent).WithSession(sessionID).WithIteration(iteratorIdx))
	return nil
}

func (r *Runner) runPrompt(ctx *util.FragsContext, ai Ai, sessionID string, session Session, iteratorIdx int,
	scope evaluators.EvalScope, aiContext *scoper.KnowledgeNode, promptResources resources.ResourceDataItems) error {
	var sessionSchema *schema.Schema
	// previously every plan was required to have a schema. With the introduction of sub-agent mode, a schema
	// may not be required, and while the final output is going to be structured, when the schema is absent
	// the agent is allowed to free
	if r.sessionManager.Schema != nil {
		var err error
		sessionSchema, err = r.sessionManager.Schema.GetSession(sessionID)
		if err != nil {
			r.logger.Info(log.NewEvent(log.ErrorEventType, log.PromptComponent).
				WithMessage("sessionID not found, switching to subagent mode").WithSession(sessionID))
		}
	}

	// ...we retry the prompt a number of times, depending on the session's attempts.
	err := retry.New(retry.Attempts(uint(session.Attempts)), retry.Delay(time.Second*5), retry.Context(ctx)).Do(func() error {
		if ctx.Err() != nil {
			r.logger.Info(log.NewEvent(log.ErrorEventType, log.PromptComponent).
				WithMessage("context cancelled").WithSession(sessionID).
				WithIteration(iteratorIdx).WithErr(ctx.Err()))
			return ctx.Err()
		}

		var data []byte
		logItem := log.NewEvent(log.StartEventType, log.PromptComponent).WithSession(sessionID).
			WithIteration(iteratorIdx)
		if len(session.Prompt) == 0 {
			logItem = logItem.WithMessage("empty")
		}
		r.logger.Info(logItem)
		prompt, err := session.RenderPrompt(scope)
		if err != nil {
			r.logger.Err(log.NewEvent(log.ErrorEventType, log.PromptComponent).
				WithMessage("failed to render prompt").WithErr(err).WithSession(sessionID).
				WithIteration(iteratorIdx))
			return err
		}
		// as this is the first phase, and there was no prePrompt, we contextualize the prompt with Frags
		// context or preCalls, if so configured.
		if !session.HasPrePrompt() {
			// we won't run contextualization on the prompt if the prompt is empty. This will allow the LLM to skip
			// the prompt execution entirely.
			if len(prompt) > 0 {
				prompt, err = r.contextualizePrompt(prompt, aiContext, session, scope)
				if err != nil {
					r.logger.Err(log.NewEvent(log.ErrorEventType, log.PromptComponent).
						WithMessage("failed to contextualize prompt").WithErr(err).WithSession(sessionID).
						WithIteration(iteratorIdx))
					return err
				}
			}
		}
		// finally, we ask the LLM for an answer. Notice we pass NO TOOLS, as only  the prePrompt is allowed
		// to use tools.
		data, err = ai.Ask(ctx, prompt, sessionSchema, ToolDefinitions{}, r, promptResources...)
		if err != nil {
			r.logger.Err(log.NewEvent(log.ErrorEventType, log.PromptComponent).WithMessage("error asking prompt").
				WithErr(err).WithSession(sessionID).WithIteration(iteratorIdx))
			return err
		}
		// we reset localResources because they've already been introduced in the context by this prompt and
		// we don't want subsequent phases to load them again.
		promptResources = make(resources.ResourceDataItems, 0)
		if sessionSchema != nil {
			if data != nil {
				// regardless data is returned and is ideally structured, considering a schema.
				// was provided. We can unmarshal it in the runner data structure.
				if err := r.safeUnmarshalDataStructure(data); err != nil {
					r.logger.Err(log.NewEvent(log.ErrorEventType, log.PromptComponent).WithMessage("failed to unmarshal data").
						WithErr(err).WithSession(sessionID).WithIteration(iteratorIdx))
					return err
				}
			}
		} else {
			if data != nil {
				// however, if the schema was not provided, we are in the "subagent" mode and data is just plain
				// text. So we are going to add that data to the output in an array of text
				if err := r.safeMergeDataStructure(map[string]any{sessionID: []any{string(data)}}); err != nil {
					return err
				}
			}
		}
		r.logger.Info(log.NewEvent(log.EndEventType, log.PromptComponent).WithSession(sessionID).
			WithIteration(iteratorIdx))
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

// loadSessionResources loads resources for a session.
func (r *Runner) loadSessionResources(ctx *util.FragsContext, sessionID string, session Session) (resources.ResourceDataItems, error) {
	sessionResources := make(resources.ResourceDataItems, 0)
	for _, resource := range session.Resources {
		if ctx.Err() != nil {
			return sessionResources, ctx.Err()
		}
		// the resource identifier can be a template, so we evaluate it here
		identifier, err := evaluators.EvaluateTemplate(resource.Identifier, r.newEvalScope().WithVars(session.Vars))
		if err != nil {
			return sessionResources, err
		}
		r.logger.Debug(log.NewEvent(log.LoadEventType, log.RunnerComponent).WithResource(identifier).WithSession(sessionID))
		resourceData, err := r.resourceLoader.LoadResource(identifier, resource.Params)
		if err != nil {
			return sessionResources, err
		}
		// We set the resource's Var. If none is defined, then AiResourceDestination is used. This will determine
		// whether the resource will end up in memory or in the Ai context
		resourceData.Var = resource.Var
		if resource.In != nil {
			resourceData.In = *resource.In
		} else {
			resourceData.In = resources.AiResourceDestination
		}

		// For each filter that has an OnResource hook for this resource identifier
		for _, t := range r.Transformers().FilterOnResource(resource.Identifier) {
			// whether the transformer will operate on byte content or resource data depends on whether the resource
			// data contains structured content or not.
			var data any = resourceData.ByteContent
			if resourceData.StructuredContent != nil {
				data = *resourceData.StructuredContent
			}
			data, err := t.Transform(ctx, data, r)
			if err != nil {
				return sessionResources, err
			}
			if err := resourceData.SetContent(data); err != nil {
				return sessionResources, err
			}
		}
		sessionResources = append(sessionResources, resourceData)
	}
	return sessionResources, nil
}

func (r *Runner) resourcesDataToVars(resources resources.ResourceDataItems) map[string]any {
	res := make(map[string]any)
	for _, resourceData := range resources {
		vx := ""
		if resourceData.Var != nil {
			vx = *resourceData.Var
		} else {
			re := regexp.MustCompile(`[^a-zA-Z0-9_]`)
			vx = re.ReplaceAllString(resourceData.Identifier, "_")
		}
		if resourceData.StructuredContent == nil {
			res[vx] = string(resourceData.ByteContent)
		} else {
			res[vx] = resourceData.StructuredContent
		}
	}
	return res
}

// runSessionWorker runs a session worker.
func (r *Runner) runSessionWorker(mainContext *util.FragsContext, index int) {
	for t := range r.sessionChan {
		// if the main context has been cancelled, we discard any message that may be on the channel to drive
		// the runner to its demise as soon as possible
		if mainContext.Err() != nil {
			r.wg.Done()
			continue
		}
		r.logger.Info(log.NewEvent(log.StartEventType, log.SessionComponent).WithSession(t.id))
		func() {
			success := true
			var sessionErr error
			// we will create a context for each session, so we can cancel it if it takes too long
			sessionContext := mainContext.Child(t.timeout)
			// This "defer" is crucial!
			// Other than canceling the context, it also ensures that:
			// 1. if the worker panics, the failure is handled gracefully
			// 2. the status is always set either to finishedSessionStatus or failedSessionStatus.
			// 3. the worker is removed from the wait group.
			defer func() {
				if err := recover(); err != nil {
					var castErr error
					if e, ok := err.(error); ok {
						castErr = e
					}
					r.logger.Err(log.NewEvent(log.ErrorEventType, log.WorkerComponent).WithMessage("worker panicked").
						WithIteration(index).WithSession(t.id).WithErr(castErr))
					success = false
				}
				sessionContext.Cancel(nil)
				if success {
					r.SetStatus(t.id, finishedSessionStatus)
				} else {
					r.SetStatus(t.id, failedSessionStatus)
					mainContext.Cancel(sessionErr)
				}
				r.logger.Info(log.NewEvent(log.EndEventType, log.SessionComponent).WithSession(t.id))
				r.wg.Done()
			}()
			r.SetStatus(t.id, runningSessionStatus)
			if err := r.runSession(sessionContext, t.id, t.session); err != nil {
				success = false
				sessionErr = err
				r.logger.Err(log.NewEvent(log.ErrorEventType, log.WorkerComponent).WithIteration(index).WithSession(t.id).WithErr(err))
			}
		}()
	}
}

// SetStatus sets the status of a session (thread-safe)
func (r *Runner) SetStatus(sessionID string, status SessionStatus) {
	r.statusMutex.Lock()
	defer r.statusMutex.Unlock()
	r.status.Store(sessionID, status)
}

// IsCompleted returns true if all sessions are completed
func (r *Runner) IsCompleted() bool {
	for _, s := range r.status.Iter() {
		if s == queuedSessionStatus {
			return false
		}
	}
	return true
}

func (r *Runner) ListFailedSessions() []string {
	failedSessions := make([]string, 0)
	for id, s := range r.status.Iter() {
		if s == failedSessionStatus {
			failedSessions = append(failedSessions, id)
		}
	}
	return failedSessions
}

func (r *Runner) RunFunction(ctx *util.FragsContext, name string, args map[string]any) (any, error) {
	f, err := r.ExternalFunctions.Resolve(name)
	if err != nil {
		return nil, err
	}
	return f.Run(ctx, args, r)
}

func (r *Runner) Logger() *log.StreamerLogger {
	return r.logger
}

func (r *Runner) Transformers() *Transformers {
	if r.sessionManager.Transformers == nil {
		return &Transformers{}
	}
	return r.sessionManager.Transformers
}

func (r *Runner) ScriptEngine() ScriptEngine {
	if r.scriptEngine == nil {
		r.logger.Warn(log.NewEvent(log.GenericEventType, log.RunnerComponent).
			WithMessage(fmt.Sprintf("no script engine provided, using dummy engine")))
		return &DummyScriptEngine{}
	}
	return r.scriptEngine
}

// newEvalScope returns a new scope for evaluating expressions.
func (r *Runner) newEvalScope() evaluators.EvalScope {
	scope := evaluators.EvalScope{
		evaluators.ParamsAttr:     r.params,
		evaluators.ContextAttr:    r.dataStructure,
		evaluators.ComponentsAttr: r.sessionManager.Components,
		evaluators.VarsAttr:       make(map[string]any),
		evaluators.IteratorAttr:   nil,
		evaluators.DbAttr:         r.db,
	}
	return scope.WithVars(r.vars)
}

// DB returns the internal database, or nil if none is configured.
func (r *Runner) DB() *zealql.Database {
	return r.db
}

// ArrayOffload returns whether array offload is enabled, and the minimum number of rows an array must have to be
// offloaded (see WithArrayOffload).
func (r *Runner) ArrayOffload() (minRows int, enabled bool) {
	return r.arrayOffload.minRows, r.arrayOffload.enabled
}
