package main

import (
	"context"
	"log"
	"time"
)

func (a *App) runScheduler(ctx context.Context) {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()

	a.checkSchedules(ctx, time.Now())
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.checkSchedules(ctx, time.Now())
		}
	}
}

func (a *App) checkSchedules(ctx context.Context, now time.Time) {
	for _, s := range a.snapshotSchedules() {
		nowInLoc := now.In(s.Loc)
		scheduled := time.Date(nowInLoc.Year(), nowInLoc.Month(), nowInLoc.Day(), s.Hour, s.Minute, 0, 0, s.Loc)
		delta := nowInLoc.Sub(scheduled)
		if delta < 0 || delta > a.cfg.SendWindow {
			continue
		}

		dateKey := nowInLoc.Format("2006-01-02")
		for _, jid := range s.Recipients {
			key := s.Key + "|" + dateKey + "|" + jid
			if a.state.WasSent(key) {
				continue
			}
			if a.state.AttemptsFor(key) >= 3 {
				continue
			}
			if !a.client.IsConnected() {
				log.Printf("[scheduler] WhatsApp desconectado; %s para %s sera tentado novamente", s.At(), jid)
				return
			}

			sendCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			err := sendMessage(sendCtx, a.client, jid, s.Text, a.resolveMedia(s.Media))
			cancel()

			a.state.IncAttempt(key)
			if err != nil {
				log.Printf("[scheduler] falha ao enviar %s -> %s: %v", s.At(), jid, err)
				_ = a.state.Save()
				continue
			}
			a.state.MarkSent(key)
			_ = a.state.Save()
			log.Printf("[scheduler] enviado %s -> %s", s.At(), jid)

			select {
			case <-ctx.Done():
				return
			case <-time.After(1500 * time.Millisecond):
			}
		}
	}
}
