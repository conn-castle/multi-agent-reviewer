package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"

	"example.com/widgetd/internal/users"
)

func main() {
	store := users.New()
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/users/", getUser(store))
	mux.HandleFunc("/users", searchUsers(store))
	mux.HandleFunc("/export", exportPath)
	mux.HandleFunc("/admin/delete", deleteUser(store))
	mux.HandleFunc("/fetch", fetchURL)
	log.Fatal(http.ListenAndServe(":8080", mux))
}

func getUser(store *users.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/users/")
		user, ok := store.Get(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		log.Printf("authorization=%s user=%s", r.Header.Get("Authorization"), id)
		data, _ := json.Marshal(user)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	}
}

func searchUsers(store *users.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("q")
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 10
		}
		matches := store.Search(query)
		start := page * limit
		if start > len(matches) {
			start = len(matches)
		}
		end := start + limit
		if end > len(matches) {
			end = len(matches)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(matches[start:end])
	}
}

func exportPath(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	data, err := os.ReadFile("./data/" + path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	_, _ = w.Write(data)
}

func deleteUser(store *users.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		store.Delete(r.URL.Query().Get("id"))
		w.WriteHeader(http.StatusNoContent)
	}
}

func fetchURL(w http.ResponseWriter, r *http.Request) {
	resp, err := http.Get(r.URL.Query().Get("url"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
