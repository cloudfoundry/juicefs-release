package worktreed

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"time"
)

type Client struct {
	c   net.Conn
	enc *json.Encoder
	dec *json.Decoder
	id  int
}

func Dial(ctx context.Context, socket string) (*Client, error) {
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	if d, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(d)
	} else {
		_ = c.SetDeadline(time.Now().Add(2 * time.Minute))
	}
	client := &Client{c: c, enc: json.NewEncoder(c), dec: json.NewDecoder(io.LimitReader(c, 128<<10))}
	if err := client.call("initialize", map[string]any{"protocolVersion": "2024-11-05", "capabilities": struct{}{}, "clientInfo": map[string]string{"name": "acceptance-app", "version": "1"}}, nil); err != nil {
		c.Close()
		return nil, err
	}
	if err := client.enc.Encode(message{Version: "2.0", Method: "notifications/initialized"}); err != nil {
		c.Close()
		return nil, err
	}
	return client, nil
}

func (c *Client) Close() error { return c.c.Close() }

func (c *Client) call(method string, params, out any) error {
	c.id++
	id := raw(c.id)
	if err := c.enc.Encode(message{Version: "2.0", ID: id, Method: method, Params: raw(params)}); err != nil {
		return err
	}
	var m message
	if err := c.dec.Decode(&m); err != nil {
		return err
	}
	if m.Version != "2.0" || string(m.ID) != string(id) || m.Error != nil {
		return errors.New("MCP request rejected")
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(m.Result, out)
}

func (c *Client) tool(name string, args map[string]string) (Reply, error) {
	var result struct{ Content []content }
	var out Reply
	if err := c.call("tools/call", map[string]any{"name": name, "arguments": args}, &result); err != nil {
		return out, err
	}
	if len(result.Content) != 1 || result.Content[0].Type != "text" {
		return out, errors.New("invalid MCP tool response")
	}
	err := json.Unmarshal([]byte(result.Content[0].Text), &out)
	return out, err
}

func (c *Client) Checkout(repo, name, revision string) (Reply, error) {
	return c.tool("checkout", map[string]string{"repository": repo, "name": name, "revision": revision})
}

func (c *Client) AuthStatus(attempt string) (Reply, error) {
	return c.tool("auth_status", map[string]string{"attempt": attempt})
}

func (c *Client) Skill(uri string) (string, error) {
	var result struct{ Contents []struct{ URI, Text string } }
	if err := c.call("resources/read", map[string]string{"uri": uri}, &result); err != nil {
		return "", err
	}
	if len(result.Contents) != 1 || result.Contents[0].URI != uri {
		return "", errors.New("invalid MCP skill response")
	}
	var out Reply
	err := json.Unmarshal([]byte(result.Contents[0].Text), &out)
	return out.Command, err
}

func Submit(ctx context.Context, socket, record string) error {
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer c.Close()
	if d, ok := ctx.Deadline(); ok {
		_ = c.SetWriteDeadline(d)
	}
	_, err = io.WriteString(c, record)
	return err
}
