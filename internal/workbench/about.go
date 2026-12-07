package workbench

import (
	"net/http"

	"github.com/Lee-xeo/Claude-Cage/internal/appupdate"
	"github.com/Lee-xeo/Claude-Cage/internal/version"
)

func (s *Server) appAbout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonReply(w, version.CurrentBuild())
		return
	}
	jsonReply(w, appupdate.CheckAbout(r.Context(), s.appUpdateConfig()))
}

// appUpdateConfig names the profile whose network settings update checks use:
// the app profile a desktop gateway was given, otherwise this server's.
func (s *Server) appUpdateConfig() string {
	if s.appUpdateConfigPath != "" {
		return s.appUpdateConfigPath
	}
	return s.configPath
}
