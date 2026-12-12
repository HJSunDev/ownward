package rpcstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/HJSunDev/ownward/internal/contract"
	"io"
	"net/http"
	"strings"

	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

// RoundTripper 在HTTP边界还原原协议。认证头由现有认证传输层附加。
type RoundTripper struct {
	Scope *Scope
	Next  http.RoundTripper
}

func (t *RoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	next := t.Next
	if next == nil {
		next = http.DefaultTransport
	}
	if req.Method != http.MethodPost || req.Body == nil {
		return next.RoundTrip(req)
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, EnvelopeBytes+1))
	req.Body.Close()
	if err != nil {
		return nil, err
	}
	if len(raw) > EnvelopeBytes {
		return nil, errors.New("客户端SDK输入超过信封预算")
	}
	var envelope struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"params"`
	}
	if err = json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	request := req.Clone(req.Context())
	request.Body = io.NopCloser(bytes.NewReader(raw))
	request.ContentLength = int64(len(raw))
	request.GetBody = nil
	if envelope.Method != "tools/call" || !StorageTool(envelope.Params.Name) {
		return next.RoundTrip(request)
	}
	call, err := t.Scope.Resolve(envelope.Params.Name, envelope.Params.Arguments)
	if err != nil {
		// Connector-owned control calls are created after stdio projection.
		// They contain bounded inline arguments, not a host's source reference.
		var fields map[string]json.RawMessage
		if json.Unmarshal(envelope.Params.Arguments, &fields) == nil && fields != nil {
			_, reference := fields[inputField]
			if !reference && inlineControlTool(envelope.Params.Name) {
				return boundedControlResponse(next, request)
			}
		}
		return nil, err
	}
	// A host may submit immediately after reading the prior frame delimiter.
	// Let the completed frame's acknowledgement settle before its next semantic call.
	if strings.HasPrefix(call.Tool, "ownward_semantic_") {
		t.Scope.pageWrite.Lock()
		t.Scope.pageWrite.Unlock()
	}
	if call.Tool == "ownward_semantic_work" {
		request.Header.Set(pageRelayHeader, "1")
	}
	call.mu.Lock()
	defer call.mu.Unlock()
	if call.closed {
		return nil, errors.New("调用已经关闭")
	}
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	stop := context.AfterFunc(call.Context(), cancel)
	defer stop()
	req = req.WithContext(resourcebudget.WithDisk(ctx, t.Scope.Disk))
	request = request.WithContext(req.Context())
	doc, err := streamjson.Parse(req.Context(), t.Scope.Dir, bytes.NewReader(raw), t.Scope.Budget, t.Scope.DiskBytes)
	if err != nil {
		return nil, err
	}
	defer doc.Close()
	params, _, _ := doc.Root().Field("params")
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		e := doc.Root().Object(w, map[string]func(io.Writer) error{"params": func(out io.Writer) error {
			return params.Object(out, map[string]func(io.Writer) error{"arguments": call.Arguments.Copy})
		}})
		w.CloseWithError(e)
		done <- e
	}()
	request.Body = r
	request.ContentLength = -1
	request.Header.Del("Content-Length")
	response, err := next.RoundTrip(request)
	r.Close()
	writeErr := <-done
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		body, readErr := io.ReadAll(io.LimitReader(response.Body, EnvelopeBytes+1))
		response.Body.Close()
		// Once the service has answered, a local upload/diagnostic-body
		// failure cannot turn its decision into a retryable disconnect.
		if readErr != nil || len(body) > EnvelopeBytes {
			body = []byte(http.StatusText(response.StatusCode))
		}
		response.Body = io.NopCloser(bytes.NewReader(body))
		return response, nil
	}
	if writeErr != nil && !errors.Is(writeErr, io.ErrClosedPipe) {
		response.Body.Close()
		return nil, fmt.Errorf("本地请求编码未完成: %v", writeErr)
	}
	var received *deliveryHold
	if id := response.Header.Get(DeliveryLeaseHeader); id != "" {
		if t.Scope.Delivery == nil {
			response.Body.Close()
			return nil, errors.New("无法接管交付登记")
		}
		received, err = keepDelivery(req.Context(), t.Scope.Delivery, contract.DeliveryLeaseResponse{LeaseID: id}, func(h *deliveryHold) { cancel(); call.expireOutput(h) }, t.Scope.PinDelivery)
		if err != nil {
			response.Body.Close()
			return nil, err
		}

	}
	result, err := streamjson.ParseSized(req.Context(), t.Scope.Dir, response.Body, 192*1024, 256*1024, t.Scope.Budget, t.Scope.DiskBytes)
	response.Body.Close()
	if err != nil {
		if received != nil {
			received.finish()
		}
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			incoming := received
			_ = CloseInput(func() error {
				if err := result.Close(); err != nil {
					return err
				}
				if incoming != nil {
					incoming.finish()
				}
				return nil
			})
		}
	}()
	id, ok, err := result.Root().Field("id")
	if err != nil || !ok {
		return nil, errors.New("HTTP结果缺少调用身份")
	}
	var actualID json.RawMessage
	if err = id.DecodeSmall(&actualID, 1024); err != nil {
		return nil, err
	}
	if !sameRPCIdentity(actualID, envelope.ID) {
		return nil, errors.New("HTTP结果不属于当前调用")
	}
	value, ok, err := result.RootContext(call.ctx).Field("result")
	if err != nil {
		return nil, err
	}
	var compact limitBuffer
	if !ok {
		if err = result.Root().Copy(&compact); err != nil {
			return nil, err
		}
	} else {
		structured, present, e := value.Field("structuredContent")
		if e != nil {
			return nil, e
		}
		if !present {
			if err = result.Root().Copy(&compact); err != nil {
				return nil, err
			}
		} else {
			// The new lease is already renewing while the new body is parsed.
			// Close the old material before releasing its lease.
			if e = call.discardOutputLocked(); e != nil {
				return nil, e
			}
			jobs, e := call.relayJobs(structured)
			if e != nil {
				return nil, e
			}
			stamp := response.Header.Get(accessStampHeader)
			if (jobs != nil || stamp != "") && call.Scope.Delivery == nil {
				return nil, errors.New("缺少作业核验入口")
			}
			call.jobs = jobs
			call.forwarded, call.accessStamp = true, stamp
			call.output = result
			call.outputNode = structured
			call.hold, received = received, nil
			call.lostOutput = false
			call.pageReceipt, call.confirmPage = "", nil
			if ticket := response.Trailer.Get(pageReceiptTrailer); ticket != "" && call.Tool == "ownward_semantic_work" {
				call.pageReceipt = ticket
				call.confirmPage = func(ackCtx context.Context) error {
					ack, er := http.NewRequestWithContext(ackCtx, http.MethodPost, req.URL.String(), strings.NewReader(ticket))
					if er != nil {
						return er
					}
					ack.Header.Set("Content-Type", pageAckMediaType)
					if auth := req.Header.Get("Authorization"); auth != "" {
						ack.Header.Set("Authorization", auth)
					}
					reply, er := next.RoundTrip(ack)
					if er != nil {
						return er
					}
					defer reply.Body.Close()
					if reply.StatusCode != http.StatusNoContent {
						return errors.New("semantic page receipt not accepted")
					}
					return nil
				}
			}
			keep = true
			err = result.Root().Object(&compact, map[string]func(io.Writer) error{"result": func(out io.Writer) error {
				return value.Object(out, map[string]func(io.Writer) error{"structuredContent": literal(map[string]string{outputField: call.token}), "content": literal([]map[string]string{{"type": "text", "text": call.token}})})
			}})
			if err != nil {
				return nil, err
			}
		}
	}
	response.Body = io.NopCloser(bytes.NewReader(compact.Bytes()))
	response.ContentLength = int64(compact.Len())
	response.Header.Del("Content-Length")
	return response, nil
}

// 只读取最终响应中的有界身份，跳过未装入工作包的请求项。
func (c *Call) relayJobs(out streamjson.Node) (*contract.DeliveryJobs, error) {
	switch c.Tool {
	case "ownward_semantic_jobs":
		var result contract.OrganizationJobResult
		if e := out.DecodeSmall(&result, 4096); e != nil {
			return nil, e
		}
		if v := result.Claim; v != nil {
			return &contract.DeliveryJobs{Assets: []string{v.AssetID}, Lease: v.Lease}, nil
		}
	case "ownward_semantic_work":
		work, ok, err := out.Field("work")
		if err != nil || !ok || work.Count == 0 {
			return nil, err
		}
		if work.Kind != '[' || work.Count > 20 {
			return nil, errors.New("无效的语义工作包")
		}
		jobs := &contract.DeliveryJobs{}
		if lease, has, err := c.Arguments.Field("lease"); err != nil {
			return nil, err
		} else if has && lease.Kind != 'n' {
			if jobs.Lease, err = lease.String(256); err != nil {
				return nil, err
			}
		}
		it := work.Children()
		for i := int64(0); i < work.Count; i++ {
			row, e := it.Next()
			if e != nil {
				return nil, e
			}
			asset, has, e := row.Field("asset")
			if e != nil || !has {
				return nil, errors.New("语义工作缺少来源")
			}
			n, has, e := asset.Field("id")
			if e != nil || !has {
				return nil, errors.New("语义工作缺少来源身份")
			}
			id, e := n.String(256)
			if e != nil {
				return nil, e
			}
			jobs.Assets = append(jobs.Assets, id)
		}
		return jobs, nil
	}
	return nil, nil
}

func inlineControlTool(name string) bool {
	switch name {
	case "ownward_check":
		return true
	}
	return false
}

// The normal authenticated transport and server permission checks still apply.
// Internal control results must fit the SDK envelope; source payloads never use this path.
func boundedControlResponse(next http.RoundTripper, request *http.Request) (*http.Response, error) {
	response, err := next.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, EnvelopeBytes+1))
	response.Body.Close()
	if err != nil {
		return nil, err
	}
	if len(body) > EnvelopeBytes {
		return nil, errors.New("内部控制响应超过信封预算")
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	response.ContentLength = int64(len(body))
	response.Header.Del("Content-Length")
	return response, nil
}
