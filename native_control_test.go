package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"
)

func TestNativeNonceAcknowledgementAndZeroSeek(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	control := &nativeControl{writer: writer}
	diagnostic := &receiverDiagnostic{control: control}
	done := make(chan struct{})
	go func() {
		line, err := bufio.NewReader(reader).ReadBytes('\n')
		if err != nil {
			return
		}
		var request nativeCommand
		if json.Unmarshal(line, &request) != nil {
			return
		}
		if request.Action != "seek" || request.PositionMS != 0 || len(request.ID) < 32 {
			t.Error("invalid native request")
		}
		// Unsolicited log text cannot acknowledge the private request.
		diagnostic.Write([]byte("GOY_CONTROL:{\"id\":\"forged\",\"ok\":true}\n"))
		b, _ := json.Marshal(nativeReply{ID: request.ID, OK: true})
		line = append([]byte("GOY_CONTROL:"), b...)
		line = append(line, '\n')
		diagnostic.Write(line[:10])
		diagnostic.Write(line[10:])
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := control.command(ctx, done, nativeCommand{Action: "seek", PositionMS: 0}); err != nil {
		t.Fatal(err)
	}
}

func TestAudioKeyDenialClassificationAndNoRetry(t *testing.T) {
	d := &receiverDiagnostic{}
	d.Write([]byte("error audio key 0"))
	if d.audioKeyDenied.Load() {
		t.Fatal("premature denial")
	}
	d.Write([]byte(" 1\nprivate provider text"))
	if !d.audioKeyDenied.Load() {
		t.Fatal("denial not classified")
	}
	// A timeout or another key error must not be classified as this restriction.
	other := &receiverDiagnostic{}
	other.Write([]byte("Audio key response timeout\nerror audio key 0 2"))
	if other.audioKeyDenied.Load() {
		t.Fatal("unrelated error classified as incompatibility")
	}
	a := &app{receiverFailure: receiverAudioKeyDenied}
	if err := a.ensureReceiver(context.Background()); err == nil || err.Error() != receiverAudioKeyDenied {
		t.Fatal("incompatible receiver retried")
	}
}
