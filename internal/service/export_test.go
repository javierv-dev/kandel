package service

import "time"

// CursorKey expone la clave del cursor a las pruebas que preparan el estado de una base anterior.
func (s *SyncService) CursorKey() string { return s.cursorKey }

// SetNow fija el reloj con el que se resuelven los conflictos.
func (s *SyncService) SetNow(now func() time.Time) { s.now = now }
