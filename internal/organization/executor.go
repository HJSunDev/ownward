package organization

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/streamjson"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/semantics"
)

type configuredExecutor struct {
	endpoint, model, key string
	argv                 []string
	policy               contract.OrganizationExecutionPolicy
}

func FromEnvironment() (contract.OrganizationExecutor, error) {
	endpoint := strings.TrimSpace(os.Getenv("OWNWARD_ORGANIZATION_ENDPOINT"))
	command := strings.TrimSpace(os.Getenv("OWNWARD_ORGANIZATION_COMMAND"))
	if endpoint == "" && command == "" {
		return nil, nil
	}
	x := &configuredExecutor{endpoint: endpoint, model: strings.TrimSpace(os.Getenv("OWNWARD_ORGANIZATION_MODEL")), key: os.Getenv("OWNWARD_ORGANIZATION_API_KEY"), policy: contract.OrganizationExecutionPolicy{TimeoutSeconds: 90, MaxSubmissions: 2, MaxAttempts: 2, MaxTokens: 65536}}
	if command != "" {
		if endpoint != "" {
			return nil, errors.New("仅可指定一种组织执行方式")
		}
		if e := json.Unmarshal([]byte(command), &x.argv); e != nil || len(x.argv) == 0 || !filepath.IsAbs(x.argv[0]) {
			return nil, errors.New("组织命令须为含绝对可执行路径的 JSON 参数数组")
		}
	}
	if raw := os.Getenv("OWNWARD_ORGANIZATION_MAX_TOKENS"); raw != "" {
		n, e := strconv.ParseInt(raw, 10, 64)
		if e != nil || n < 1 {
			return nil, errors.New("组织 token 额度无效")
		}
		x.policy.MaxTokens = n
	}
	return x, x.Validate(context.Background())
}
func (x *configuredExecutor) Descriptor() contract.OrganizationExecutorDescriptor {
	if len(x.argv) > 0 {
		return contract.OrganizationExecutorDescriptor{ID: "configured-process", Kind: "command", Version: "1"}
	}
	return contract.OrganizationExecutorDescriptor{ID: x.model, Kind: "openai-http", Version: "1"}
}
func (x *configuredExecutor) Policy() contract.OrganizationExecutionPolicy { return x.policy }
func (x *configuredExecutor) Capacity(ctx context.Context) error           { return ctx.Err() }
func (x *configuredExecutor) Validate(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := x.policy.Validate(); err != nil {
		return err
	}
	if len(x.argv) > 0 {
		if _, e := exec.LookPath(x.argv[0]); e != nil {
			return errors.New("配置的组织命令不可执行")
		}
		return nil
	}
	u, e := url.Parse(x.endpoint)
	if e != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || x.model == "" {
		return errors.New("组织端点或模型无效")
	}
	local := strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !(local && u.Scheme == "http") {
		return errors.New("外部组织端点需要 HTTPS")
	}
	return nil
}

type boundedOutput struct{ buf bytes.Buffer }

func (b *boundedOutput) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 256*1024 {
		return 0, errors.New("组织结果超出预算")
	}
	return b.buf.Write(p)
}

func (x *configuredExecutor) Execute(ctx context.Context, t contract.OrganizationTask, submit contract.OrganizationSubmit, progress func(contract.OrganizationUsage) error) (contract.OrganizationUsage, error) {
	var usage contract.OrganizationUsage
	var response []byte
	if len(x.argv) > 0 {
		src, e := t.Work.Open(ctx)
		if e != nil {
			return usage, e
		}
		defer src.Close()
		correction, e := json.Marshal(t.Correction)
		if e != nil {
			return usage, e
		}
		request := io.MultiReader(strings.NewReader(`{"work":`), src, strings.NewReader(`,"max_tokens":`+strconv.FormatInt(t.MaxTokens, 10)+`,"correction":`), bytes.NewReader(correction), strings.NewReader("}"))
		cmd := exec.CommandContext(ctx, x.argv[0], x.argv[1:]...)
		cmd.WaitDelay = 2 * time.Second
		cmd.Env = []string{}
		for _, key := range []string{"PATH", "SystemRoot", "TEMP", "TMP", "TMPDIR", "LANG"} {
			if v, ok := os.LookupEnv(key); ok {
				cmd.Env = append(cmd.Env, key+"="+v)
			}
		}
		var output boundedOutput
		cmd.Stdin = request
		cmd.Stdout = &output
		cmd.Stderr = io.Discard
		if e = cmd.Start(); e != nil {
			return usage, errors.New("configured organization command failed to start")
		}
		usage.ModelRequests = 1
		usage.UsageIncomplete = true
		if e = cmd.Wait(); e != nil {
			return usage, errors.New("组织工作进程执行失败")
		}
		var envelope struct {
			Submission json.RawMessage            `json:"submission"`
			Usage      contract.OrganizationUsage `json:"usage"`
		}
		if e = json.Unmarshal(output.buf.Bytes(), &envelope); e != nil || len(envelope.Submission) == 0 {
			return usage, errors.New("组织工作进程未返回有效提交")
		}
		response = envelope.Submission
		usage = envelope.Usage
	} else {
		instruction := "Return a JSON semantic submission with status complete or uncertain and analysis. Use analysis.organization for the grounded graph and analysis.inferred_contexts for applicable contexts. " + semantics.OrganizationInstruction()
		schema := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"status", "analysis"}, "properties": map[string]any{
			"status":      map[string]any{"type": "string", "enum": []string{"complete", "uncertain"}},
			"uncertainty": map[string]string{"type": "string"}, "analysis": map[string]any{"type": "object", "properties": map[string]any{
				"summary": map[string]string{"type": "string"}, "organization": semantics.OrganizationOutputSchema()}}}}
		schemaBytes, e := json.Marshal(schema)
		if e != nil {
			return usage, e
		}
		remaining := t.MaxTokens - int64(len(instruction)+len(schemaBytes)) - 256
		if remaining < 1 {
			return usage, boundedstore.ErrOrganizationBudget
		}
		header, e := json.Marshal(map[string]any{"model": x.model, "max_tokens": remaining, "response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "semantic_submission", "schema": schema}}})
		if e != nil {
			return usage, e
		}
		src, e := t.Work.Open(ctx)
		if e != nil {
			return usage, e
		}
		body, writer := io.Pipe()
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			defer src.Close()
			_, err := writer.Write(header[:len(header)-1])
			if err == nil {
				_, err = io.WriteString(writer, `,"messages":[{"role":"system","content":`)
			}
			if err == nil {
				message, _ := json.Marshal(instruction)
				_, err = writer.Write(message)
			}
			if err == nil {
				_, err = io.WriteString(writer, `},{"role":"user","content":`)
			}
			if err == nil {
				err = streamjson.WriteString(ctx, writer, src)
			}
			if err == nil && t.Correction != "" {
				correction, _ := json.Marshal(t.Correction)
				_, err = io.WriteString(writer, `},{"role":"user","content":`+string(correction))
			}
			if err == nil {
				_, err = io.WriteString(writer, `}]}`)
			}
			writer.CloseWithError(err)
		}()
		defer func() { _ = body.Close(); <-finished }()
		endpoint := strings.TrimRight(x.endpoint, "/")
		if !strings.HasSuffix(endpoint, "/chat/completions") {
			endpoint += "/chat/completions"
		}
		req, e := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
		if e != nil {
			return usage, e
		}
		req.Header.Set("Content-Type", "application/json")
		if x.key != "" {
			req.Header.Set("Authorization", "Bearer "+x.key)
		}
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		var sent atomic.Bool
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{WroteHeaders: func() { sent.Store(true) }}))
		res, e := client.Do(req)
		if sent.Load() || res != nil {
			usage.ModelRequests = 1
			usage.UsageIncomplete = true
		}
		if e != nil {
			return usage, errors.New("组织端点不可用")
		}
		defer res.Body.Close()
		if res.StatusCode < 200 || res.StatusCode > 299 {
			return usage, errors.New("组织端点未接受请求")
		}
		var output boundedOutput
		if _, e = io.Copy(&output, io.LimitReader(res.Body, 256*1024+1)); e != nil {
			return usage, e
		}
		var completion struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
			Usage struct {
				Total int64 `json:"total_tokens"`
			} `json:"usage"`
		}
		if e = json.Unmarshal(output.buf.Bytes(), &completion); e != nil || len(completion.Choices) != 1 {
			return usage, errors.New("组织端点未返回一个结构化结果")
		}
		response = []byte(completion.Choices[0].Message.Content)
		usage.TotalTokens = completion.Usage.Total
	}
	if usage.TotalTokens < 0 || usage.TotalTokens > t.TokenBudget {
		return usage, errors.New("组织执行器报告的 token 用量越界")
	}
	usage.Executor = x.Descriptor()
	usage.ModelRequests = 1
	usage.UsageIncomplete = usage.TotalTokens <= 0
	if e := progress(usage); e != nil {
		return usage, e
	}
	ok, _, e := submit(ctx, response)
	if ok {
		usage.Submissions = 1
	}
	return usage, e
}
