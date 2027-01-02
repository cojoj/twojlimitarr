package twojlimit

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
)

var ErrServerRequired = errors.New("TwojLimit requires a server download for this file")

type ServerFile struct {
	ID       json.Number     `json:"id"`
	Original string          `json:"url"`
	Name     string          `json:"filename_full"`
	Size     json.Number     `json:"filesize_bytes"`
	Status   json.RawMessage `json:"status"`
	URL      string          `json:"download_url"`
}

func (p *Client) StartServer(ctx context.Context, hash string, reserve func() error) error {
	result, err := p.submit(ctx, hash, "server", reserve)
	if err != nil {
		return err
	}
	var response struct {
		Message string          `json:"message"`
		Error   json.RawMessage `json:"error"`
		Logged  json.RawMessage `json:"logged"`
	}
	if !validAccountStatus(result) || json.Unmarshal(result["file"], &response) != nil ||
		truth(response.Error) || response.Message != "success" || len(response.Logged) > 0 && !loggedIn(response.Logged) {
		return errors.New("TwojLimit did not confirm the server download")
	}
	return nil
}

func (p *Client) ServerFiles(ctx context.Context) ([]ServerFile, error) {
	result, err := p.call(ctx, "files/get", url.Values{})
	if err != nil {
		return nil, err
	}
	var files []ServerFile
	if !validAccountStatus(result) || json.Unmarshal(result["files"], &files) != nil || files == nil {
		return nil, errors.New("invalid TwojLimit server file list")
	}
	return files, nil
}
