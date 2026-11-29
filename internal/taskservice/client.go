package taskservice

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"

	"github.com/hszjj221/troupe/internal/taskdb"
	"github.com/hszjj221/troupe/internal/taskflow"
)

type Client struct{ http *http.Client }

func Dial(ctx context.Context, socket string) (*Client, error) {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	c := &Client{http: &http.Client{Transport: tr}}
	if err := c.request(ctx, http.MethodGet, "/v1/ready", nil, nil); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Client) Close() { c.http.CloseIdleConnections() }

func (c *Client) Start(ctx context.Context, repoPath, goal string) (taskflow.View, error) {
	var v taskflow.View
	err := c.request(ctx, http.MethodPost, "/v1/tasks", startRequest{Repo: repoPath, Goal: goal}, &v)
	return v, err
}

func (c *Client) Status(ctx context.Context, id string) (taskflow.View, error) {
	var v taskflow.View
	err := c.request(ctx, http.MethodGet, "/v1/tasks/"+url.PathEscape(id), nil, &v)
	return v, err
}

func (c *Client) Change(ctx context.Context, id string, change taskdb.Change) (taskflow.View, error) {
	var v taskflow.View
	err := c.request(ctx, http.MethodPost, "/v1/tasks/"+url.PathEscape(id)+"/commands", change, &v)
	return v, err
}

func (c *Client) request(ctx context.Context, method, path string, in, out any) error {
	body := &bytes.Buffer{}
	if in != nil {
		if err := json.NewEncoder(body).Encode(in); err != nil {
			return err
		}
	}
	request, err := http.NewRequestWithContext(ctx, method, "http://troupe"+path, body)
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	d := json.NewDecoder(response.Body)
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var p problem
		if err := d.Decode(&p); err == nil && p.Error != "" {
			return fmt.Errorf("daemon: %s", p.Error)
		}
		return fmt.Errorf("daemon: HTTP %s", response.Status)
	}
	if out == nil {
		return nil
	}
	return d.Decode(out)
}
