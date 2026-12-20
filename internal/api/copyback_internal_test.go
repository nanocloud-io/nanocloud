package api

import (
	"strings"
	"testing"

	"github.com/nanocloud-io/nanocloud/internal/services"
)

const copyOf = "app_restored_1202_ab12cd34ef56"

// The service page already offers the connection string behind a reveal; what
// is shown after a restore must be something that can be pasted into a shell
// whose history is kept.
func TestCopyBackCommand_HasNoPassword(t *testing.T) {
	const pw = "s3cr3tPa55w0rd"
	out := func(url string) services.View {
		return services.View{Outputs: []services.OutputValue{
			{ID: "host", Value: "192.168.122.50:5432"},
			{ID: "url", Secret: true, Value: url},
			{ID: "psql", Secret: true, Value: `psql "` + url + `"`},
		}}
	}
	got := copyBackFor(out("postgres://app:"+pw+"@192.168.122.50:5432/app"), copyOf)
	want := copyBack{
		Connect:  "psql -h 192.168.122.50 -p 5432 -U app " + copyOf,
		CopyBack: "pg_dump -h 192.168.122.50 -p 5432 -U app -t <table> " + copyOf + " | psql -h 192.168.122.50 -p 5432 -U app app",
	}
	if got != want {
		t.Fatalf("postgres: got %+v, want %+v", got, want)
	}

	my := services.View{Outputs: []services.OutputValue{
		{ID: "host", Value: "192.168.122.51:3306"},
		{ID: "url", Secret: true, Value: "mysql://app:" + pw + "@192.168.122.51:3306/app"},
	}}
	got = copyBackFor(my, copyOf)
	want = copyBack{
		Connect:  "mysql -h 192.168.122.51 -P 3306 -u app -p app",
		CopyBack: "INSERT INTO <table> SELECT * FROM " + copyOf + ".<table>;",
	}
	if got != want {
		t.Fatalf("mysql: got %+v, want %+v", got, want)
	}
	for _, s := range []string{got.Connect, got.CopyBack, want.Connect} {
		if strings.Contains(s, pw) || strings.Contains(s, "://") {
			t.Errorf("%q carries the connection string", s)
		}
	}
}

// What cannot be shown safely is not shown, rather than shown wrong.
func TestCopyBackCommand_IsEmptyWhenTheConnectionIsNotWhatItExpects(t *testing.T) {
	host := services.OutputValue{ID: "host", Value: "192.168.122.50:5432"}
	url := func(v string) services.View {
		return services.View{Outputs: []services.OutputValue{host, {ID: "url", Secret: true, Value: v}}}
	}
	for name, v := range map[string]services.View{
		"no connection":                    {},
		"another kind":                     url("redis://app:pw@192.168.122.50:5432/app"),
		"a shell in the host":              url("postgres://app:pw@192.168.122.50;reboot:5432/app"),
		"a space in the user":              url("postgres://ap%20p:pw@192.168.122.50:5432/app"),
		"a host that is not the one shown": url("postgres://app:pw@10.9.9.9:5432/app"),
		"no port":                          url("postgres://app:pw@192.168.122.50/app"),
		"a query":                          url("postgres://app:pw@192.168.122.50:5432/app?sslmode=disable"),
	} {
		if got := copyBackFor(v, copyOf); got != (copyBack{}) {
			t.Errorf("%s: got %+v", name, got)
		}
	}
	if got := copyBackFor(url("postgres://app:pw@192.168.122.50:5432/app"), "app;x"); got != (copyBack{}) {
		t.Errorf("a copy name with a shell in it: %+v", got)
	}
}
