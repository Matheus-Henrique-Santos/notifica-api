package whatsapp

import (
	"testing"
	"time"
)

func TestVerifySignature(t *testing.T) {
	corpo := []byte(`{"object":"whatsapp_business_account"}`)
	// Vetor calculado fora do Go (Python hmac).
	h := "sha256=4b590d2917669029f2858051aeb8de139ef37aa8ac23e04fca1a1dbc289633f8"
	if !VerifySignature("segredo-do-app", h, corpo) {
		t.Fatal("assinatura válida recusada")
	}
	if VerifySignature("outro", h, corpo) || VerifySignature("segredo-do-app", h, []byte(`{}`)) ||
		VerifySignature("segredo-do-app", "4b590d29", corpo) || VerifySignature("", h, corpo) {
		t.Fatal("assinatura inválida aceita")
	}
}

func TestParseStatuses(t *testing.T) {
	corpo := []byte(`{"object":"whatsapp_business_account","entry":[{"id":"1","changes":[
	  {"field":"messages","value":{"messaging_product":"whatsapp","statuses":[
	    {"id":"wamid.A","status":"delivered","timestamp":"1765000000","recipient_id":"5511999990000"},
	    {"id":"wamid.B","status":"failed","timestamp":"1765000100","errors":[{"code":131026,"title":"Message undeliverable","error_data":{"details":"número sem WhatsApp"}}]}
	  ]}},
	  {"field":"messages","value":{"messages":[{"from":"5511","id":"wamid.IN","type":"text"}]}},
	  {"field":"account_update","value":{}}
	]}]}`)
	got, err := ParseStatuses(corpo)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("status = %+v", got)
	}
	if got[0].MessageID != "wamid.A" || got[0].Status != StatusDelivered || !got[0].At.Equal(time.Unix(1765000000, 0)) {
		t.Fatalf("delivered = %+v", got[0])
	}
	if got[1].Status != StatusFailed || got[1].Error != "meta 131026: Message undeliverable: número sem WhatsApp" {
		t.Fatalf("failed = %+v", got[1])
	}
	if _, err := ParseStatuses([]byte(`{"object":"page"}`)); err == nil {
		t.Fatal("object de outro produto aceito")
	}
	if _, err := ParseStatuses([]byte(`não é json`)); err == nil {
		t.Fatal("corpo inválido aceito")
	}
}
