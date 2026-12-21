package adapter

import (
	"errors"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type category struct {
	ID              int
	Name, Directory string
}

var categories = []category{
	{1000, "Console", "console"}, {2000, "Movies", "movies"},
	{3000, "Audio", "audio"}, {4000, "PC", "pc"},
	{5000, "TV", "tv"}, {6000, "XXX", "xxx"},
	{7000, "Books", "books"}, {8000, "Other", "other"},
}

var hdPattern = regexp.MustCompile(`(?i)\b(?:720p|1080[pi])\b`)
var yearPattern = regexp.MustCompile(`\b(?:19|20)[0-9]{2}\b`)
var tvPattern = regexp.MustCompile(`(?i)\bS[0-9]{1,3}(?:E[0-9]{1,4})*\b|\b[0-9]{1,2}x[0-9]{2,3}\b`)
var consolePattern = regexp.MustCompile(`(?i)\b(?:PS[1-5]|PSP|PSV|XBOX|X360|WIIU?|NSW|SWITCH)\b`)
var adultPattern = regexp.MustCompile(`(?i)\bXXX\b`)
var pcPattern = regexp.MustCompile(`(?i)\b(?:WIN32|WIN64|WINDOWS|MACOS|LINUX|PCGAME)\b`)

// The provider supplies filenames, not trusted category metadata. Keep ambiguous files in Other.
func classify(name string) int {
	name = strings.ReplaceAll(name, "_", ".")
	ext := strings.ToLower(filepath.Ext(name))
	switch {
	case adultPattern.MatchString(name):
		return 6000
	case consolePattern.MatchString(name):
		return 1000
	case pcPattern.MatchString(name):
		return 4000
	case audioFile(name):
		return 3000
	}
	switch ext {
	case ".epub", ".pdf", ".mobi", ".azw", ".azw3", ".cbz", ".cbr", ".djvu":
		return 7000
	case ".exe", ".msi", ".dmg", ".pkg", ".deb", ".rpm", ".apk", ".appimage":
		return 4000
	case ".nsp", ".xci", ".cia", ".nds", ".3ds":
		return 1000
	}
	if tvPattern.MatchString(name) {
		if hdPattern.MatchString(name) {
			return 5040
		}
		return 5000
	}
	if videoFile(name) && yearPattern.MatchString(name) {
		return 2000
	}
	return 8000
}

func videoFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mkv", ".mp4", ".webm", ".avi", ".mov", ".m4v", ".ts", ".m2ts", ".mpg", ".mpeg", ".wmv":
		return true
	}
	return false
}

func audioFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp3", ".flac", ".wav", ".ogg", ".opus", ".m4a", ".m4b", ".aac", ".aiff", ".wma":
		return true
	}
	return false
}

func categoryDirectory(id int) string {
	for _, c := range categories {
		if id/1000 == c.ID/1000 {
			return c.Directory
		}
	}
	return "other"
}

func validDownloadCategory(name string) bool {
	for _, c := range categories {
		if name == c.Directory {
			return true
		}
	}
	return false
}

func parseCategories(raw string) ([]int, error) {
	if raw == "" {
		return nil, nil
	}
	var ids []int
	for _, value := range strings.Split(raw, ",") {
		id, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || id < 1000 || id >= 9000 {
			return nil, errors.New("unsupported search category")
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func matchesCategory(id int, requested []int) bool {
	if len(requested) == 0 {
		return true
	}
	for _, want := range requested {
		if id == want || (want%1000 == 0 && want/1000 == id/1000) {
			return true
		}
	}
	return false
}
