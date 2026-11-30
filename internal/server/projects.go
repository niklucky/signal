package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/niklucky/signal/internal/store"
)

type projectForm struct {
	store.Project
	Error string
}

func (s *Server) renderProjectForm(w http.ResponseWriter, r *http.Request, status int, f projectForm) {
	title := "New project"
	if f.ID != 0 {
		title = "Edit project"
	}
	s.render(w, r, status, "project_form", title, "checks", f)
}

func (s *Server) handleNewProject(w http.ResponseWriter, r *http.Request) {
	s.renderProjectForm(w, r, http.StatusOK, projectForm{})
}

func (s *Server) handleEditProject(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	p, err := s.store.GetProject(r.Context(), sessionFrom(r.Context()).Org.ID, id)
	if err != nil {
		s.storeErr(w, r, err)
		return
	}
	s.renderProjectForm(w, r, http.StatusOK, projectForm{Project: p})
}

func (s *Server) handleSaveProject(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	orgID := sessionFrom(ctx).Org.ID
	var f projectForm
	if r.PathValue("id") != "" {
		id, ok := pathID(r)
		if !ok {
			s.notFound(w, r)
			return
		}
		f.ID = id
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	f.Name = strings.TrimSpace(r.PostForm.Get("name"))
	if f.Name == "" || !utf8.ValidString(f.Name) || utf8.RuneCountInString(f.Name) > 100 || strings.ContainsFunc(f.Name, unicode.IsControl) {
		f.Error = "Enter a project name of 1 to 100 characters on one line."
		s.renderProjectForm(w, r, http.StatusUnprocessableEntity, f)
		return
	}
	id, err := s.store.SaveProject(ctx, orgID, f.Project)
	if errors.Is(err, store.ErrProjectNameTaken) {
		f.Error = "A project with this name already exists."
		s.renderProjectForm(w, r, http.StatusUnprocessableEntity, f)
		return
	}
	if err != nil {
		s.storeErr(w, r, err)
		return
	}
	s.setFlash(w, "Project saved.")
	http.Redirect(w, r, "/#project-"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

func (s *Server) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	if err := s.store.DeleteProject(r.Context(), sessionFrom(r.Context()).Org.ID, id); err != nil {
		s.storeErr(w, r, err)
		return
	}
	s.setFlash(w, "Project removed. Its checks are now ungrouped.")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleSetCheckProject(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	projectID, err := strconv.ParseInt(r.PostForm.Get("project_id"), 10, 64)
	if err != nil || projectID < 0 {
		http.Error(w, "invalid project", http.StatusBadRequest)
		return
	}
	if err := s.store.SetCheckProject(r.Context(), sessionFrom(r.Context()).Org.ID, id, projectID); err != nil {
		s.storeErr(w, r, err)
		return
	}
	s.setFlash(w, "Check project saved.")
	http.Redirect(w, r, "/checks/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}
