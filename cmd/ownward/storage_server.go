package main

import (
	"github.com/HJSunDev/ownward/internal/adapter/mcpserver"
	"github.com/HJSunDev/ownward/internal/assembly"
)

func productServer(r *assembly.Runtime) *mcpserver.StorageServer {
	s := r.Streaming()
	return mcpserver.NewStreamingStorage(s, version, s.Scratch, s.Budget, s.DiskBytes)
}
