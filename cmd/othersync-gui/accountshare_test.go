package main

import (
	"reflect"
	"testing"

	"github.com/otherworld-dev/othersync/internal/account"
	"github.com/otherworld-dev/othersync/internal/overlay"
)

func TestShareAccountsMainFirst(t *testing.T) {
	st := &account.Store{
		Accounts: []account.Account{
			{ID: "a", ServerURL: "https://one.example.com", LoginName: "alex"},
			{ID: "b", ServerURL: "https://two.example.com/cloud", LoginName: "sam"},
		},
		DefaultID: "b",
	}
	want := []overlay.SharedAccount{
		{Server: "https://two.example.com/cloud", Login: "sam"},
		{Server: "https://one.example.com", Login: "alex"},
	}
	if got := shareAccounts(st); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := shareAccounts(&account.Store{}); len(got) != 0 {
		t.Errorf("no accounts gave %v", got)
	}
}
