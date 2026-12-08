package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

type Schedule struct {
	Hour       int
	Minute     int
	Loc        *time.Location
	TZ         string
	Recipients []string
	Media      string
	Text       string
	Key        string
	Line       int
}

func (s Schedule) At() string {
	return fmt.Sprintf("%02d:%02d", s.Hour, s.Minute)
}

var scheduleHeaderRe = regexp.MustCompile(`^===\s*(\d{1,2}):(\d{2})(?:\s+(\S+))?\s*$`)

func LoadSchedules(path, defaultTZ string) ([]Schedule, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var (
		schedules []Schedule
		cur       *Schedule
		body      strings.Builder
		inBody    bool
		lineNo    int
	)

	finalize := func() error {
		if cur == nil {
			return nil
		}
		cur.Text = strings.Trim(body.String(), "\n")
		if len(cur.Recipients) == 0 {
			return fmt.Errorf("linha %d: bloco %s sem TO:", cur.Line, cur.At())
		}
		if strings.TrimSpace(cur.Text) == "" && strings.TrimSpace(cur.Media) == "" {
			return fmt.Errorf("linha %d: bloco %s sem texto e sem midia", cur.Line, cur.At())
		}
		cur.Recipients = uniqueStrings(cur.Recipients)
		cur.Key = scheduleKey(*cur)
		schedules = append(schedules, *cur)
		cur = nil
		body.Reset()
		inBody = false
		return nil
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024), 4*1024*1024)
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()

		if m := scheduleHeaderRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			if err := finalize(); err != nil {
				return nil, err
			}
			hour, _ := strconv.Atoi(m[1])
			minute, _ := strconv.Atoi(m[2])
			if hour < 0 || hour > 23 || minute < 0 || minute > 59 {
				return nil, fmt.Errorf("linha %d: horario invalido %s:%s", lineNo, m[1], m[2])
			}
			tz := m[3]
			if tz == "" {
				tz = defaultTZ
			}
			loc, err := time.LoadLocation(tz)
			if err != nil {
				return nil, fmt.Errorf("linha %d: timezone invalido %q: %w", lineNo, tz, err)
			}
			cur = &Schedule{Hour: hour, Minute: minute, Loc: loc, TZ: tz, Line: lineNo}
			continue
		}

		if cur == nil {
			continue
		}

		if inBody {
			body.WriteString(line)
			body.WriteString("\n")
			continue
		}

		trimmed := strings.TrimSpace(line)
		upper := strings.ToUpper(trimmed)
		switch {
		case trimmed == "" || strings.HasPrefix(trimmed, "#"):
			continue
		case strings.HasPrefix(upper, "TO:"):
			rest := strings.TrimSpace(trimmed[3:])
			for _, part := range strings.FieldsFunc(rest, func(r rune) bool {
				return r == ',' || r == ';' || r == ' ' || r == '\t'
			}) {
				if part != "" {
					cur.Recipients = append(cur.Recipients, part)
				}
			}
		case strings.HasPrefix(upper, "MEDIA:"):
			cur.Media = strings.TrimSpace(trimmed[6:])
		case trimmed == "---":
			inBody = true
		default:
			return nil, fmt.Errorf("linha %d: comando desconhecido no cabecalho: %q", lineNo, trimmed)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if err := finalize(); err != nil {
		return nil, err
	}
	if len(schedules) == 0 {
		return nil, fmt.Errorf("nenhum horario encontrado em %s", path)
	}

	sort.Slice(schedules, func(i, j int) bool {
		if schedules[i].Hour != schedules[j].Hour {
			return schedules[i].Hour < schedules[j].Hour
		}
		return schedules[i].Minute < schedules[j].Minute
	})
	return schedules, nil
}

func scheduleKey(s Schedule) string {
	raw := fmt.Sprintf("%02d:%02d|%s|%s|%s", s.Hour, s.Minute, strings.Join(s.Recipients, ","), s.Media, s.Text)
	sum := sha1.Sum([]byte(raw))
	return hex.EncodeToString(sum[:])[:12]
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

type State struct {
	mu       sync.Mutex
	path     string
	Sent     map[string]string `json:"sent"`
	Attempts map[string]int    `json:"attempts"`
}

func LoadState(path string) (*State, error) {
	s := &State{
		path:     path,
		Sent:     make(map[string]string),
		Attempts: make(map[string]int),
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, s); err != nil {
			return nil, err
		}
	}
	if s.Sent == nil {
		s.Sent = make(map[string]string)
	}
	if s.Attempts == nil {
		s.Attempts = make(map[string]int)
	}
	return s, nil
}

func (s *State) WasSent(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.Sent[key]
	return ok
}

func (s *State) MarkSent(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Sent[key] = time.Now().Format(time.RFC3339)
}

func (s *State) AttemptsFor(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Attempts[key]
}

func (s *State) IncAttempt(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Attempts[key]++
}

func (s *State) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func sendMessage(ctx context.Context, cli *whatsmeow.Client, jidStr, text, mediaPath string) error {
	jid, err := types.ParseJID(jidStr)
	if err != nil {
		return fmt.Errorf("jid invalido %q: %w", jidStr, err)
	}
	if mediaPath == "" {
		_, err = cli.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(text)})
		return err
	}

	data, err := os.ReadFile(mediaPath)
	if err != nil {
		return fmt.Errorf("nao foi possivel ler a midia: %w", err)
	}
	mimetype := mime.TypeByExtension(strings.ToLower(filepath.Ext(mediaPath)))
	if mimetype == "" {
		mimetype = "image/jpeg"
	}
	up, err := cli.Upload(ctx, data, whatsmeow.MediaImage)
	if err != nil {
		return fmt.Errorf("falha no upload da midia: %w", err)
	}

	img := &waE2E.ImageMessage{
		Caption:       proto.String(text),
		Mimetype:      proto.String(mimetype),
		URL:           proto.String(up.URL),
		DirectPath:    proto.String(up.DirectPath),
		MediaKey:      up.MediaKey,
		FileEncSHA256: up.FileEncSHA256,
		FileSHA256:    up.FileSHA256,
		FileLength:    proto.Uint64(up.FileLength),
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		img.Width = proto.Uint32(uint32(cfg.Width))
		img.Height = proto.Uint32(uint32(cfg.Height))
	}

	_, err = cli.SendMessage(ctx, jid, &waE2E.Message{ImageMessage: img})
	return err
}
