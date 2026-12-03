package web

import (
	"errors"
	"net/http"
	"strings"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/s3x"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
)

type connData struct {
	Conn       *store.Connection
	Buckets    []*store.Bucket
	Discovered []string
	TestError  string
	HasCreds   bool
}

func (s *Server) connList(w http.ResponseWriter, r *http.Request) {
	conns, err := s.A.Store.ListConnections(r.Context())
	if err != nil {
		s.fail(w, r, err, "/")
		return
	}
	buckets, _ := s.A.Store.ListBuckets(r.Context(), 0)
	s.render(w, r, "connections", &Page{Title: "S3-Verbindungen", Nav: "connections", Data: map[string]any{"Conns": conns, "Buckets": buckets}})
}

func (s *Server) connNew(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "connection", &Page{Title: "Neue S3-Verbindung", Nav: "connections", Data: &connData{Conn: &store.Connection{Region: "us-east-1"}}})
}

func (s *Server) connEdit(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	c, err := s.A.Store.GetConnection(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	bs, _ := s.A.Store.ListBuckets(r.Context(), id)
	s.render(w, r, "connection", &Page{Title: "S3-Verbindung " + c.Name, Nav: "connections", Data: &connData{Conn: c, Buckets: bs, HasCreds: len(c.SecretKey) > 0}})
}

func (s *Server) connSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c := &store.Connection{}
	if r.PathValue("id") != "" {
		id, err := pathID(r, "id")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if c, err = s.A.Store.GetConnection(ctx, id); err != nil {
			http.NotFound(w, r)
			return
		}
	}
	c.Name = strings.TrimSpace(r.FormValue("name"))
	c.Endpoint = strings.TrimSpace(r.FormValue("endpoint"))
	c.Region = strings.TrimSpace(r.FormValue("region"))
	c.PathStyle = formBool(r, "path_style")
	c.SkipTLSVerify = formBool(r, "skip_tls_verify")
	c.CompatMode = formBool(r, "compat_mode")
	c.CAPEM = strings.TrimSpace(r.FormValue("ca_pem"))
	ak, sk := strings.TrimSpace(r.FormValue("access_key")), r.FormValue("secret_key")

	errs := map[string]string{}
	if c.Name == "" || len(c.Name) > 100 {
		errs["name"] = "Name erforderlich (max. 100 Zeichen)"
	}
	if err := s3x.ValidateEndpoint(c.Endpoint); err != nil {
		errs["endpoint"] = err.Error()
	}
	if c.ID == 0 && (ak == "" || sk == "") {
		errs["access_key"] = "Access Key und Secret Key sind erforderlich"
	}
	if (ak == "") != (sk == "") {
		errs["access_key"] = "Zum Ändern bitte Access Key und Secret Key gemeinsam angeben"
	}
	if len(ak) > 256 || len(sk) > 512 || len(c.CAPEM) > 64<<10 {
		errs["access_key"] = "Eingabe zu lang"
	}
	if len(errs) > 0 {
		s.render(w, r, "connection", &Page{Title: "S3-Verbindung", Nav: "connections", Data: &connData{Conn: c, HasCreds: c.ID != 0}, Errors: errs})
		return
	}
	var seal store.SealFunc
	if ak != "" {
		seal = s.A.SealConn(ak, sk)
	}
	isNew := c.ID == 0
	if err := s.A.Store.SaveConnection(ctx, c, seal); err != nil {
		errs["name"] = "Speichern fehlgeschlagen: " + err.Error()
		s.render(w, r, "connection", &Page{Title: "S3-Verbindung", Nav: "connections", Data: &connData{Conn: c}, Errors: errs})
		return
	}
	if isNew {
		s.audit(r, "connection_created", c.Name)
	} else {
		s.audit(r, "connection_updated", c.Name+map[bool]string{true: " (Zugangsdaten geändert)", false: ""}[ak != ""])
	}
	if c.SkipTLSVerify {
		s.flash(r, "warn", "TLS-Zertifikatsprüfung ist für diese Verbindung deaktiviert – nur für Testumgebungen verwenden.")
	}
	if strings.HasPrefix(c.Endpoint, "http://") {
		s.flash(r, "warn", "Endpoint ohne TLS (http://): Zugangsdaten-Signaturen und Daten werden unverschlüsselt übertragen.")
	}
	s.flash(r, "ok", "Verbindung gespeichert. Jetzt testen und Buckets hinzufügen.")
	s.redirect(w, r, "/connections/"+itoa(c.ID))
}

func (s *Server) connDelete(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	c, err := s.A.Store.GetConnection(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.A.Store.DeleteConnection(r.Context(), id); err != nil {
		s.fail(w, r, errors.New("Verbindung wird noch von Buckets verwendet – zuerst Buckets entfernen"), "/connections/"+itoa(id))
		return
	}
	s.audit(r, "connection_deleted", c.Name)
	s.flash(r, "ok", "Verbindung gelöscht.")
	s.redirect(w, r, "/connections")
}

func (s *Server) connTest(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	c, err := s.A.Store.GetConnection(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	bs, _ := s.A.Store.ListBuckets(r.Context(), id)
	d := &connData{Conn: c, Buckets: bs, HasCreds: true}
	names, err := s.A.TestConnection(r.Context(), c)
	if err != nil {
		d.TestError = err.Error()
		// ListBuckets may be denied by policy; check registered buckets individually
		cl, cerr := s.A.ClientForConnection(c)
		if cerr == nil {
			for _, b := range bs {
				if berr := s3x.TestBucket(r.Context(), cl, b.Name); berr == nil {
					d.Discovered = append(d.Discovered, b.Name)
				}
			}
		}
	} else {
		d.Discovered = names
	}
	s.render(w, r, "connection", &Page{Title: "S3-Verbindung " + c.Name, Nav: "connections", Data: d})
}

func (s *Server) bucketAdd(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	c, err := s.A.Store.GetConnection(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	back := "/connections/" + itoa(id)
	names := r.Form["bucket"]
	if n := strings.TrimSpace(r.FormValue("manual")); n != "" {
		names = append(names, n)
	}
	if len(names) == 0 {
		s.fail(w, r, errors.New("Kein Bucket ausgewählt"), back)
		return
	}
	cl, err := s.A.ClientForConnection(c)
	if err != nil {
		s.fail(w, r, err, back)
		return
	}
	added := 0
	for _, n := range names {
		n = strings.TrimSpace(n)
		if !s3x.ValidBucketName(n) {
			s.flash(r, "error", "Ungültiger Bucket-Name: "+n)
			continue
		}
		if err := s3x.TestBucket(r.Context(), cl, n); err != nil {
			s.flash(r, "error", "Bucket "+n+" nicht erreichbar: "+s3x.FriendlyError(err))
			continue
		}
		b := &store.Bucket{ConnectionID: id, Name: n, UseSource: formBool(r, "use_source"), UseTarget: formBool(r, "use_target")}
		if err := s.A.Store.SaveBucket(r.Context(), b); err != nil {
			s.flash(r, "error", "Bucket "+n+": bereits registriert?")
			continue
		}
		added++
		s.audit(r, "bucket_added", c.Name+"/"+n)
	}
	if added > 0 {
		s.flash(r, "ok", itoa(int64(added))+" Bucket(s) hinzugefügt.")
	}
	s.redirect(w, r, back)
}

func (s *Server) bucketUpdate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.A.Store.GetBucket(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b.UseSource, b.UseTarget = formBool(r, "use_source"), formBool(r, "use_target")
	if err := s.A.Store.SaveBucket(r.Context(), b); err != nil {
		s.fail(w, r, err, "/connections/"+itoa(b.ConnectionID))
		return
	}
	s.audit(r, "bucket_updated", b.ConnName+"/"+b.Name)
	s.flash(r, "ok", "Bucket "+b.Name+" aktualisiert.")
	s.redirect(w, r, "/connections/"+itoa(b.ConnectionID))
}

func (s *Server) bucketDelete(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.A.Store.GetBucket(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.A.Store.DeleteBucket(r.Context(), id); err != nil {
		s.fail(w, r, errors.New("Bucket wird noch von Backup-Jobs verwendet"), "/connections/"+itoa(b.ConnectionID))
		return
	}
	s.audit(r, "bucket_deleted", b.ConnName+"/"+b.Name)
	s.flash(r, "ok", "Bucket-Registrierung entfernt (Daten im Bucket bleiben unverändert).")
	s.redirect(w, r, "/connections/"+itoa(b.ConnectionID))
}

