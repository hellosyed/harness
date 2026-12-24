package server

import "net/http"

func upload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxUpload)
	if err := save(r); err != nil {
		http.Error(w, "image too large", http.StatusRequestEntityTooLarge)
	}
}
