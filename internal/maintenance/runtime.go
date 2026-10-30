package maintenance

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	et "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/smithy-go/middleware"
)

const TableName = "MultiAgentReviewerLifecycle"

type scopeKey struct{}
type parentKey struct{}

func WithParent(ctx context.Context, arn string) context.Context {
	return context.WithValue(ctx, parentKey{}, arn)
}

type scope struct {
	mu         sync.Mutex
	registered bool
	id         string
	store      Store
}

// Wrap establishes invocation ownership; registration is lazy, immediately
// before the first durable AWS write. Pure reads keep working while quiesced.
func Wrap(handler any, cfg aws.Config, table string) lambda.Handler {
	return wrap(handler, cfg, table, false)
}

// WrapWriter registers internal mutating invocations before external effects,
// including GitHub status mutations that precede their AWS receipts.
func WrapWriter(handler any, cfg aws.Config, table string) lambda.Handler {
	return wrap(handler, cfg, table, true)
}
func wrap(handler any, cfg aws.Config, table string, eager bool) lambda.Handler {
	h := lambda.NewHandler(handler)
	raw := dynamodb.NewFromConfig(cfg)
	store := Store{API: raw, Table: table}
	return invokeHandler(func(ctx context.Context, payload []byte) ([]byte, error) {
		if table == "" {
			return h.Invoke(ctx, payload)
		}
		invocation, ok := lambdacontext.FromContext(ctx)
		if !ok || invocation.AwsRequestID == "" {
			return nil, errors.New("bounded Lambda invocation identity is required")
		}
		// Async retries reuse AwsRequestID. Each bounded attempt needs its own
		// writer row so an earlier crashed attempt cannot reject this one or
		// have its lifetime shortened by this attempt's Finish.
		var attempt [16]byte
		if _, e := rand.Read(attempt[:]); e != nil {
			return nil, fmt.Errorf("Lambda writer attempt identity unavailable: %w", e)
		}
		sc := &scope{id: invocation.AwsRequestID + "-" + hex.EncodeToString(attempt[:]), store: store}
		ctx = context.WithValue(ctx, scopeKey{}, sc)
		if eager && statusDLQ(payload) {
			saved, e := store.DeferStatus(ctx, payload)
			if !saved || e != nil {
				return nil, errors.Join(ErrStatusUnavailable, e)
			}
			return nil, nil
		}
		if eager {
			parent := InvocationParent(payload)
			fixture, e := store.FixtureParent(ctx, parent)
			if e != nil {
				return nil, e
			}
			if fixture {
				ctx = WithParent(ctx, parent)
			} else {
				if e = store.Register(ctx, LambdaWriter(sc.id, time.Now()), false); e != nil {
					if errors.Is(e, ErrPaused) {
						saved, saveErr := store.DeferStatus(ctx, payload)
						if saved {
							if saveErr != nil {
								return nil, errors.Join(ErrStatusUnavailable, saveErr)
							}
							return nil, nil
						}
					}
					return nil, e
				}
				sc.registered = true
			}
		}
		defer func() {
			if sc.registered {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				if e := store.Finish(cleanup, sc.id); e != nil {
					slog.ErrorContext(cleanup, "maintenance_writer_finish_failed", "writer", sc.id, "error_type", fmt.Sprintf("%T", e))
				}
			}
		}()
		return h.Invoke(ctx, payload)
	})
}

// Configure is installed on every application SDK client. Native workflow/task
// registration happens before StartExecution/RunTask, including lost responses;
// ordinary writers check the same transactional key as gate closure.
func Configure(cfg aws.Config, table string) aws.Config {
	if table == "" {
		return cfg
	}
	store := Store{API: dynamodb.NewFromConfig(cfg), Table: table}
	cfg.APIOptions = append(append([]func(*middleware.Stack) error(nil), cfg.APIOptions...), func(stack *middleware.Stack) error {
		if e := guardLaunchSend(stack); e != nil {
			return e
		}
		return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("MARMaintenance", func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			switch in.Parameters.(type) {
			case *sfn.StartExecutionInput, *ecs.RunTaskInput:
				if managed, _ := ctx.Value(managedLaunch{}).(bool); managed {
					return next.HandleInitialize(ctx, in)
				}
				return store.runLaunch(ctx, in.Parameters, func(ctx context.Context) (middleware.InitializeOutput, middleware.Metadata, error) {
					return next.HandleInitialize(ctx, in)
				})
			}
			if e := before(ctx, store, in.Parameters); e != nil {
				return middleware.InitializeOutput{}, middleware.Metadata{}, e
			}
			return next.HandleInitialize(ctx, in)
		}), middleware.Before)
	})
	return cfg
}
func before(ctx context.Context, store Store, input any) error {
	name := reflect.TypeOf(input)
	if name == nil {
		return errors.New("AWS request identity is missing")
	}
	if name.Kind() == reflect.Pointer {
		name = name.Elem()
	}
	operation := name.Name()
	if query, ok := input.(*rdsdata.ExecuteStatementInput); ok && aws.ToString(query.SecretArn) == os.Getenv("MAR_HISTORY_SECRET_ARN") && os.Getenv("MAR_HISTORY_SECRET_ARN") != "" {
		return nil
	}
	for _, prefix := range []string{"Get", "Describe", "List", "BatchGet", "Query", "Scan", "Head", "Receive"} {
		if strings.HasPrefix(operation, prefix) {
			return nil
		}
	}
	parent, _ := ctx.Value(parentKey{}).(string)
	if parent == "" {
		parent = os.Getenv("MAR_LIFECYCLE_PARENT")
	}
	if parent != "" {
		fixture, e := store.FixtureParent(ctx, parent)
		if e != nil {
			return e
		}
		if fixture {
			return nil
		}
	}
	if ephemeralAuth(input) {
		return nil
	}
	// Read-only dashboard session/status reads bypass registration; every actual
	// mutation, including SDK-based evidence/status/DLQ work, registers here.
	if sc, ok := ctx.Value(scopeKey{}).(*scope); ok {
		sc.mu.Lock()
		defer sc.mu.Unlock()
		if sc.registered {
			return nil
		}
		if e := store.Register(ctx, LambdaWriter(sc.id, time.Now()), false); e != nil {
			return e
		}
		sc.registered = true
		return nil
	}
	// ECS writes are owned by the exact native parent execution registered before
	// admission. Its terminal state and every task are reconciled before backup.
	parent, _ = ctx.Value(parentKey{}).(string)
	if parent == "" {
		parent = os.Getenv("MAR_LIFECYCLE_PARENT")
	}
	if parent != "" {
		open, e := store.Open(ctx, "writers_open")
		if e != nil {
			return e
		}
		if !open {
			return ErrPaused
		}
		return store.VerifyParent(ctx, parent)
	}
	if id := os.Getenv("MAR_LIFECYCLE_WRITER"); id != "" {
		open, e := store.Open(ctx, "writers_open")
		if e != nil {
			return e
		}
		if !open {
			return ErrPaused
		}
		return store.VerifyTask(ctx, id, "")
	}
	return errors.New("durable mutation has no bounded invocation/native workflow owner")
}

// RegisterTask persists a deterministic request before ECS receives it. The
// task can prove its own identity even if the caller loses the launch response.
func (s Store) RegisterTask(ctx context.Context, request *ecs.RunTaskInput) (Writer, error) {
	w, e := taskWriter(request)
	if e != nil {
		return w, e
	}
	return w, s.Ensure(ctx, w, true)
}
func taskWriter(request *ecs.RunTaskInput) (Writer, error) {
	token, cluster, definition := aws.ToString(request.ClientToken), aws.ToString(request.Cluster), aws.ToString(request.TaskDefinition)
	if len(token) < 36 || cluster == "" || definition == "" {
		return Writer{}, errors.New("native task requires a deterministic token, cluster and definition")
	}
	sum := sha256.Sum256([]byte(cluster + token))
	w := Writer{ID: "ecs-" + hex.EncodeToString(sum[:]), Kind: "ecs-request", Native: cluster, Token: token, Definition: definition, Started: time.Now().Unix()}
	request.StartedBy = aws.String(token[:36])
	if request.Overrides == nil {
		request.Overrides = &et.TaskOverride{}
	}
	for i := range request.Overrides.ContainerOverrides {
		c := &request.Overrides.ContainerOverrides[i]
		if aws.ToString(c.Name) != "host" {
			continue
		}
		found := false
		for j := range c.Environment {
			if aws.ToString(c.Environment[j].Name) == "MAR_LIFECYCLE_WRITER" {
				c.Environment[j].Value = aws.String(w.ID)
				found = true
			}
		}
		if !found {
			c.Environment = append(c.Environment, et.KeyValuePair{Name: aws.String("MAR_LIFECYCLE_WRITER"), Value: aws.String(w.ID)})
		}
	}
	w.Pin = hashValue(request)
	return w, nil
}

// VerifyTask verifies a retained request without an expiry. Actual native
// termination, rather than a caller lease, is required to remove this writer.
func (s Store) VerifyTask(ctx context.Context, id, arn string) error {
	out, e := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: Key("writer/" + id), ConsistentRead: aws.Bool(true)})
	if e != nil {
		return e
	}
	if out == nil {
		return errors.New("native task ownership response is empty")
	}
	read := func(k string) string {
		v, _ := out.Item[k].(*types.AttributeValueMemberS)
		if v == nil {
			return ""
		}
		return v.Value
	}
	if read("launch_state") == "rejected" || read("launch_state") == "finished" {
		return errors.New("native task launch was authoritatively rejected")
	}
	if read("kind") != "ecs-request" || read("token") == "" || read("definition") == "" {
		return errors.New("native task has no durable launch request")
	}
	if arn != "" {
		// The native task independently verifies its ECS identity at entry. A
		// response-less start remains safely discoverable by token during drain.
		if !strings.HasPrefix(arn, "arn:aws:ecs:") || !strings.Contains(arn, ":task/") {
			return errors.New("native task identity is invalid")
		}
	}
	return nil
}

type TaskAPI interface {
	DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error)
}

// AuthorizeTask runs before the host can read provider credentials or call a
// native provider. A direct launch must match the retained request and ECS's
// authoritative task metadata; workflow launches retain their registered parent.
func (s Store) AuthorizeTask(ctx context.Context, api TaskAPI, parent, id, arn string) error {
	fixture, e := s.FixtureParent(ctx, parent)
	if e != nil {
		return e
	}
	if fixture {
		parts := strings.SplitN(arn, ":task/", 2)
		if len(parts) != 2 || !strings.Contains(parts[1], "/") {
			return errors.New("fixture native task identity is invalid")
		}
		cluster := strings.SplitN(parts[1], "/", 2)[0]
		native, e := api.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: aws.String(cluster), Tasks: []string{arn}})
		if e != nil {
			return e
		}
		if native == nil || len(native.Tasks) != 1 || len(native.Failures) != 0 {
			return errors.New("fixture native task cannot be verified")
		}
		task := native.Tasks[0]
		if aws.ToString(task.TaskArn) != arn || aws.ToString(task.Group) != parent || aws.ToString(task.LastStatus) == "STOPPED" {
			return errors.New("fixture native task belongs to another execution")
		}
		out, e := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: Key(Control), ConsistentRead: aws.Bool(true)})
		if e != nil {
			return e
		}
		if out == nil {
			return errors.New("fixture definitions unavailable")
		}
		value, ok := out.Item["fixture_definitions"].(*types.AttributeValueMemberS)
		var definitions []string
		if !ok || json.Unmarshal([]byte(value.Value), &definitions) != nil {
			return errors.New("fixture definitions are invalid")
		}
		for _, definition := range definitions {
			if aws.ToString(task.TaskDefinitionArn) == definition {
				return nil
			}
		}
		return errors.New("task definition is outside the operation's credential-free fixture")
	}
	open, e := s.Open(ctx, "writers_open")
	if e != nil {
		return e
	}
	if !open {
		return ErrPaused
	}
	if parent != "" {
		return s.VerifyParent(ctx, parent)
	}
	if e := s.VerifyTask(ctx, id, arn); e != nil {
		return e
	}
	out, e := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: Key("writer/" + id), ConsistentRead: aws.Bool(true)})
	if e != nil {
		return e
	}
	if out == nil {
		return errors.New("native launch request is unavailable")
	}
	read := func(k string) string {
		v, _ := out.Item[k].(*types.AttributeValueMemberS)
		if v == nil {
			return ""
		}
		return v.Value
	}
	token, cluster, definition := read("token"), read("native"), read("definition")
	if len(token) < 36 || arn == "" {
		return errors.New("native task identity is unavailable")
	}
	native, e := api.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: aws.String(cluster), Tasks: []string{arn}})
	if e != nil {
		return e
	}
	if native == nil || len(native.Failures) != 0 || len(native.Tasks) != 1 {
		return errors.New("native task identity cannot be verified")
	}
	task := native.Tasks[0]
	if aws.ToString(task.TaskArn) != arn || aws.ToString(task.StartedBy) != token[:36] || aws.ToString(task.TaskDefinitionArn) != definition || aws.ToString(task.LastStatus) == "STOPPED" {
		return errors.New("native task does not match its retained launch request")
	}
	return s.TaskLaunched(ctx, id, arn)
}
func hashValue(v any) string {
	b, _ := json.Marshal(v)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
func (s Store) Ensure(ctx context.Context, w Writer, admission bool) error {
	out, e := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: Key("writer/" + w.ID), ConsistentRead: aws.Bool(true)})
	if e != nil {
		return e
	}
	if out != nil && len(out.Item) > 0 {
		native, _ := out.Item["native"].(*types.AttributeValueMemberS)
		pin, _ := out.Item["pin"].(*types.AttributeValueMemberS)
		if native == nil || pin == nil || native.Value != w.Native {
			return errors.New("native writer identity was reused with different work")
		}
		if pin.Value == "" && w.Pin != "" {
			_, e := s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{{Update: &types.Update{TableName: aws.String(s.Table), Key: Key("writer/" + w.ID), UpdateExpression: aws.String("SET pin=:new"), ConditionExpression: aws.String("#native=:native AND pin=:old"), ExpressionAttributeNames: map[string]string{"#native": "native"}, ExpressionAttributeValues: map[string]types.AttributeValue{":new": S(w.Pin), ":old": S(""), ":native": S(w.Native)}}}}})
			if Conflict(e) {
				return s.Ensure(ctx, w, admission)
			}
			return e
		}
		if w.Pin != "" && pin.Value != w.Pin {
			return errors.New("native writer identity was reused with different work")
		}

		return nil
	}
	e = s.Register(ctx, w, admission)
	if errors.Is(e, ErrConflict) {
		return s.Ensure(ctx, w, admission)
	}
	return e
}
func (s Store) VerifyParent(ctx context.Context, parent string) error {
	sum := sha256.Sum256([]byte(parent))
	out, e := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: Key("writer/sfn-" + hex.EncodeToString(sum[:])), ConsistentRead: aws.Bool(true)})
	if e != nil {
		return e
	}
	if out == nil || len(out.Item) == 0 {
		return errors.New("native execution has no durable writer registration")
	}
	if state, ok := out.Item["launch_state"].(*types.AttributeValueMemberS); ok && (state.Value == "rejected" || state.Value == "finished") {
		return errors.New("native execution launch was authoritatively rejected")
	}
	return nil
}
func (s Store) Invoke(ctx context.Context, id string, fn func(context.Context) error) error {
	if s.Table == "" {
		return fn(ctx)
	}
	if e := s.Register(ctx, LambdaWriter(id, time.Now()), true); e != nil {
		return e
	}
	e := fn(ctx)
	finish := s.Finish(context.WithoutCancel(ctx), id)
	return errors.Join(e, finish)
}

type invokeHandler func(context.Context, []byte) ([]byte, error)

func (h invokeHandler) Invoke(ctx context.Context, raw []byte) ([]byte, error) { return h(ctx, raw) }

// Session/OAuth state remains writable during maintenance; durable grants and
// settings never use these namespaces. Restrict exemption to the auth table.
func ephemeralAuth(input any) bool {
	valid := func(table *string, item map[string]types.AttributeValue) bool {
		if aws.ToString(table) == "" || aws.ToString(table) != os.Getenv("MAR_AUTH_TABLE") {
			return false
		}
		pk, ok := item["pk"].(*types.AttributeValueMemberS)
		if !ok {
			return false
		}
		for _, prefix := range []string{"session:", "flow:", "login-rate:"} {
			if strings.HasPrefix(pk.Value, prefix) {
				return true
			}
		}
		return false
	}
	switch r := input.(type) {
	case *dynamodb.PutItemInput:
		return valid(r.TableName, r.Item)
	case *dynamodb.DeleteItemInput:
		return valid(r.TableName, r.Key)
	case *dynamodb.UpdateItemInput:
		return valid(r.TableName, r.Key)
	case *dynamodb.TransactWriteItemsInput:
		if len(r.TransactItems) == 0 {
			return false
		}
		for _, i := range r.TransactItems {
			switch {
			case i.Put != nil:
				if !valid(i.Put.TableName, i.Put.Item) {
					return false
				}
			case i.Delete != nil:
				if !valid(i.Delete.TableName, i.Delete.Key) {
					return false
				}
			case i.Update != nil:
				if !valid(i.Update.TableName, i.Update.Key) {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	return false
}

// Only the retained controller writes fixture_execution. Ordinary application
// writer registrations cannot grant this narrow verification exception.
func (s Store) FixtureParent(ctx context.Context, parent string) (bool, error) {
	if parent == "" {
		return false, nil
	}
	out, e := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: Key(Control), ConsistentRead: aws.Bool(true)})
	if e != nil {
		return false, e
	}
	if out == nil {
		return false, errors.New("fixture authority is unavailable")
	}
	v, ok := out.Item["fixture_execution"].(*types.AttributeValueMemberS)
	return ok && v.Value != "" && v.Value == parent, nil
}

func (s Store) TaskLaunched(ctx context.Context, id, arn string) error {
	if id == "" || arn == "" {
		return errors.New("native launch identity is missing")
	}
	_, e := s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{{Update: &types.Update{TableName: aws.String(s.Table), Key: Key("writer/" + id), UpdateExpression: aws.String("SET task_arn=:arn"), ConditionExpression: aws.String("attribute_exists(pk) AND (attribute_not_exists(task_arn) OR task_arn=:empty OR task_arn=:arn)"), ExpressionAttributeValues: map[string]types.AttributeValue{":arn": S(arn), ":empty": S("")}}}}})
	return e
}
