package main

import "testing"

func TestMusePendingRequestCompletes(t *testing.T) {
	p := &musePendingRequest{done: make(chan museRequestResult, 1)}
	p.onFrame(&museServiceFrame{Kind: museFrameResponse, Response: &museAppResponse{Status: 200, Body: []byte("{\"ok\":"), EndBody: false}})
	p.onFrame(&museServiceFrame{Kind: museFrameBodyChunk, Chunk: &museBodyChunk{Data: []byte("true}"), EndBody: true}})
	res := <-p.done
	if res.err != nil || res.status != 200 || string(res.body) != "{\"ok\":true}" {
		t.Fatalf("unexpected result: %+v body=%s", res, res.body)
	}
}

func TestMusePendingRequestReset(t *testing.T) {
	p := &musePendingRequest{done: make(chan museRequestResult, 1)}
	p.onFrame(&museServiceFrame{Kind: museFrameReset, Reset: &museReset{Code: 5, Reason: "boom"}})
	res := <-p.done
	if res.err == nil {
		t.Fatal("expected error on reset")
	}
}

func TestMusePendingRequestBodyBeforeHead(t *testing.T) {
	p := &musePendingRequest{done: make(chan museRequestResult, 1)}
	p.onFrame(&museServiceFrame{Kind: museFrameBodyChunk, Chunk: &museBodyChunk{Data: []byte("x"), EndBody: true}})
	res := <-p.done
	if res.err == nil {
		t.Fatal("expected error on body before head")
	}
}
