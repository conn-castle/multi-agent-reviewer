package management

import (
	"context"
	"strings"
	"testing"
)

func TestPaidAuthorizationUsesNumericCurrentGrant(t *testing.T) {
	ctx := context.Background()
	store := &memoryStore{records: map[string]Record{}}
	c := Config{ClientID: "id", ClientSecret: "secret", Origin: "https://mar.example", Owner: User{ID: 1, Login: "owner", Type: "User"}, Generation: strings.Repeat("g", 43)}
	if ok, e := AuthorizePaid(ctx, c, store, 1); e != nil || !ok {
		t.Fatalf("owner %v %v", ok, e)
	}
	if ok, e := AuthorizePaid(ctx, c, store, 2); e != nil || ok {
		t.Fatalf("ungranted %v %v", ok, e)
	}
	if e := store.Create(ctx, grantsKey(c), userKey(2), Record{User: User{ID: 2, Login: "renamed-admin"}, Grant: strings.Repeat("a", 43)}); e != nil {
		t.Fatal(e)
	}
	if ok, e := AuthorizePaid(ctx, c, store, 2); e != nil || !ok {
		t.Fatalf("admin %v %v", ok, e)
	}
	c.Generation = strings.Repeat("n", 43)
	if ok, e := AuthorizePaid(ctx, c, store, 2); e != nil || ok {
		t.Fatalf("old generation authorized %v %v", ok, e)
	}
}
