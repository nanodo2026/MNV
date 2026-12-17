package main

import (
	_ "embed"
	"log"
)

// Fixed on-board arm/disarm voice prompts (frank, 2026-12-13): the board
// speaks these itself on an actual state change; they are not sent over
// the device link each time.
//
//go:embed arm.wav
var armVoiceWAV []byte

//go:embed disarm.wav
var disarmVoiceWAV []byte

// playArmVoice speaks "Arm" or "Disarm" in the background after an actual
// arm-state change. It is skipped while another customer message plays.
func playArmVoice(armed bool) {
	wav := disarmVoiceWAV
	word := "Disarm"
	if armed {
		wav = armVoiceWAV
		word = "Arm"
	}
	go func() {
		if !customerPlaying.CompareAndSwap(false, true) {
			log.Printf("MOTION: %s voice skipped, speaker busy", word)
			return
		}
		defer customerPlaying.Store(false)
		if err := playCustomerWAV(wav); err != nil {
			log.Printf("MOTION: %s voice failed: %v", word, err)
			return
		}
		log.Printf("MOTION: %s voice played", word)
	}()
}
