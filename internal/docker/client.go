// Package docker is a small client for the Docker Engine API, spoken
// directly over the unix socket with net/http. It covers only what
// minipaas needs: containers, their logs, images and one network.
package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
)

var ErrNotFound = errors.New("docker: not found")

type Client struct {
	hc *http.Client
}

func New(socket string) *Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}
	return &Client{hc: &http.Client{Transport: tr}}
}

// request sends one API call. The host part of the URL is ignored by the
// unix dialer; leaving the version out of the path lets the daemon use its own.
func (c *Client) request(ctx context.Context, method, path string, q url.Values, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	u := "http://docker" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		var e struct{ Message string }
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = json.Unmarshal(b, &e)
		if e.Message == "" {
			e.Message = string(b)
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, e.Message)
		}
		return nil, fmt.Errorf("docker %s %s: %d %s", method, path, resp.StatusCode, e.Message)
	}
	return resp, nil
}

func (c *Client) call(ctx context.Context, method, path string, q url.Values, body, out any) error {
	resp, err := c.request(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) Ping(ctx context.Context) error {
	return c.call(ctx, http.MethodGet, "/_ping", nil, nil, nil)
}

// ContainerSpec is the subset of a container create request minipaas sets.
type ContainerSpec struct {
	Image      string            `json:"Image"`
	Env        []string          `json:"Env,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
	HostConfig HostConfig        `json:"HostConfig"`
}

type HostConfig struct {
	NetworkMode   string        `json:"NetworkMode,omitempty"`
	Memory        int64         `json:"Memory,omitempty"`
	NanoCPUs      int64         `json:"NanoCpus,omitempty"`
	PidsLimit     int64         `json:"PidsLimit,omitempty"`
	SecurityOpt   []string      `json:"SecurityOpt,omitempty"`
	CapDrop       []string      `json:"CapDrop,omitempty"`
	RestartPolicy RestartPolicy `json:"RestartPolicy"`
	LogConfig     *LogConfig    `json:"LogConfig,omitempty"`
}

type RestartPolicy struct {
	Name string `json:"Name"`
}

type LogConfig struct {
	Type   string            `json:"Type"`
	Config map[string]string `json:"Config,omitempty"`
}

func (c *Client) CreateContainer(ctx context.Context, name string, spec ContainerSpec) (string, error) {
	var out struct{ Id string }
	err := c.call(ctx, http.MethodPost, "/containers/create", url.Values{"name": {name}}, spec, &out)
	return out.Id, err
}

func (c *Client) StartContainer(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, nil)
}

// StopContainer sends SIGTERM and gives the process timeout seconds before SIGKILL.
func (c *Client) StopContainer(ctx context.Context, id string, timeout int) error {
	return c.call(ctx, http.MethodPost, "/containers/"+id+"/stop", url.Values{"t": {strconv.Itoa(timeout)}}, nil, nil)
}

func (c *Client) RemoveContainer(ctx context.Context, id string) error {
	err := c.call(ctx, http.MethodDelete, "/containers/"+id, url.Values{"force": {"1"}}, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

type ContainerState struct {
	Running  bool
	Status   string
	ExitCode int
}

func (c *Client) InspectContainer(ctx context.Context, id string) (ContainerState, error) {
	var out struct{ State ContainerState }
	err := c.call(ctx, http.MethodGet, "/containers/"+id+"/json", nil, nil, &out)
	return out.State, err
}

type ContainerSummary struct {
	Id     string
	Names  []string
	Labels map[string]string
	State  string
}

// ListContainers lists containers, stopped ones included, carrying label.
func (c *Client) ListContainers(ctx context.Context, label string) ([]ContainerSummary, error) {
	f, _ := json.Marshal(map[string][]string{"label": {label}})
	var out []ContainerSummary
	err := c.call(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"1"}, "filters": {string(f)}}, nil, &out)
	return out, err
}

// Logs streams a container's stdout and stderr, demultiplexed, one chunk
// per frame. It returns when the stream ends or ctx is cancelled.
func (c *Client) Logs(ctx context.Context, id string, follow bool, tail int, w io.Writer) error {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {strconv.Itoa(tail)}}
	if follow {
		q.Set("follow", "1")
	}
	resp, err := c.request(ctx, http.MethodGet, "/containers/"+id+"/logs", q, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return Demux(resp.Body, w)
}

// Demux decodes Docker's multiplexed stream: each frame is an 8-byte header
// (stream type, three zero bytes, big-endian payload length) and a payload.
func Demux(r io.Reader, w io.Writer) error {
	hdr := make([]byte, 8)
	for {
		if _, err := io.ReadFull(r, hdr); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return err
		}
		n := binary.BigEndian.Uint32(hdr[4:])
		if _, err := io.CopyN(w, r, int64(n)); err != nil {
			return err
		}
	}
}

func (c *Client) ImageExists(ctx context.Context, ref string) (bool, error) {
	err := c.call(ctx, http.MethodGet, "/images/"+ref+"/json", nil, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (c *Client) RemoveImage(ctx context.Context, ref string) error {
	err := c.call(ctx, http.MethodDelete, "/images/"+ref, nil, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// EnsureNetwork creates a bridge network unless it exists.
func (c *Client) EnsureNetwork(ctx context.Context, name string) error {
	err := c.call(ctx, http.MethodGet, "/networks/"+name, nil, nil, nil)
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	return c.call(ctx, http.MethodPost, "/networks/create", nil,
		map[string]any{"Name": name, "Driver": "bridge", "CheckDuplicate": true}, nil)
}
