package slackbot

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Join is one Slack channel a project joined. Link is the link the user gave,
// kept only so `ao slack-bot list` can show it.
type Join struct {
	Channel string `json:"channel"`
	Link    string `json:"link"`
}

// ChannelFromLink takes the channel id from a Slack link to a channel, a
// top-level message, or a thread reply: all of them contain
// /archives/<channel id>. Nothing else in the link is read.
func ChannelFromLink(link string) (string, bool) {
	_, rest, ok := strings.Cut(link, "/archives/")
	if !ok {
		return "", false
	}
	channel, _, _ := strings.Cut(rest, "/")
	channel, _, _ = strings.Cut(channel, "?")
	return channel, channel != ""
}

func joinsDir(stateDir string) string {
	return filepath.Join(stateDir, "slack-bot", "joins")
}

// ReadJoins returns the channels project joined; none when it has no file.
func ReadJoins(stateDir, project string) ([]Join, error) {
	data, err := os.ReadFile(filepath.Join(joinsDir(stateDir), project+".json")) // #nosec G304 -- file under the AO state dir.
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var joins []Join
	err = json.Unmarshal(data, &joins)
	return joins, err
}

// WriteJoins replaces project's join file. The directory is 0700 and the file
// 0600; it is written to a temporary file and renamed, so serve never reads a
// partial file.
func WriteJoins(stateDir, project string, joins []Join) error {
	dir := joinsDir(stateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if joins == nil {
		joins = []Join{}
	}
	data, err := json.MarshalIndent(joins, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+project+".*.tmp") // created 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, project+".json"))
}

// joinedProjects lists the projects whose join file names channel.
func joinedProjects(stateDir, channel string) ([]string, error) {
	entries, err := os.ReadDir(joinsDir(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var projects []string
	for _, entry := range entries {
		project, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		joins, err := ReadJoins(stateDir, project)
		if err != nil {
			return nil, err
		}
		for _, join := range joins {
			if join.Channel == channel {
				projects = append(projects, project)
				break
			}
		}
	}
	return projects, nil
}
