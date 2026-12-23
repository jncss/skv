package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jncss/skv"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
)

const (
	// Només s'escolta a la màquina local: l'API dona accés al sistema de fitxers
	listenAddr = "localhost:8011"
	serverURL  = "http://localhost:8011/"

	// Temps màxim d'espera fins que el navegador carrega la pàgina
	startupTimeout = 60 * time.Second
	// Temps sense senyals d'una pàgina per considerar-la tancada. Ha de ser llarg:
	// els navegadors alenteixen els temporitzadors de les pestanyes en segon pla
	clientTimeout = 10 * time.Minute
	// Marge després de tancar l'última pàgina, per si només s'està recarregant
	closeGrace = 5 * time.Second

	idleTimeout = 5 * time.Minute
)

var (
	clients = newClientTracker(time.Now())
	dbPool  = &connectionPool{conns: make(map[string]*dbConnection)}

	// Directori de treball
	baseDir = workingDir()
)

func workingDir() string {
	dir, err := os.Getwd()
	if err != nil {
		return "."
	}
	return dir
}

// clientTracker sap quines pàgines hi ha obertes, per tancar el servidor quan
// no en queda cap
type clientTracker struct {
	mu         sync.Mutex
	seen       map[string]time.Time
	connected  bool // Alguna pàgina s'ha connectat
	emptySince time.Time
}

func newClientTracker(now time.Time) *clientTracker {
	return &clientTracker{seen: make(map[string]time.Time), emptySince: now}
}

func (t *clientTracker) alive(id string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seen[id] = now
	t.connected = true
}

func (t *clientTracker) closed(id string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.seen, id)
	t.emptySince = now
}

// allClosed indica si ja no queda cap pàgina oberta
func (t *clientTracker) allClosed(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, last := range t.seen {
		if now.Sub(last) > clientTimeout {
			delete(t.seen, id)
		}
	}
	if len(t.seen) > 0 {
		return false
	}
	if !t.connected {
		return now.Sub(t.emptySince) > startupTimeout
	}
	return now.Sub(t.emptySince) > closeGrace
}

// dbConnection gestiona l'accés a una base de dades. El mutex protegeix tots els
// camps i es manté bloquejat mentre es fa servir la base de dades
type dbConnection struct {
	mu       sync.Mutex
	db       *skv.SKV // nil si està tancada
	opts     *skv.Options
	lastUsed time.Time
}

func (conn *dbConnection) close() error {
	if conn.db == nil {
		return nil
	}
	err := conn.db.Close()
	conn.db = nil
	conn.opts = nil
	return err
}

// connectionPool manté obertes les bases de dades que s'estan fent servir
type connectionPool struct {
	mu    sync.Mutex
	conns map[string]*dbConnection // Per ruta absoluta
}

// lock retorna la connexió d'un fitxer, oberta o no, amb accés exclusiu. S'ha
// d'alliberar amb conn.mu.Unlock
func (p *connectionPool) lock(path string) *dbConnection {
	p.mu.Lock()
	conn, exists := p.conns[path]
	if !exists {
		conn = &dbConnection{}
		p.conns[path] = conn
	}
	p.mu.Unlock()

	conn.mu.Lock()
	return conn
}

func (p *connectionPool) all() map[string]*dbConnection {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.conns)
}

// closeIdle tanca les connexions inactives
func (p *connectionPool) closeIdle(now time.Time) {
	for path, conn := range p.all() {
		if !conn.mu.TryLock() {
			continue // S'està fent servir
		}
		if conn.db != nil && now.Sub(conn.lastUsed) > idleTimeout {
			if err := conn.close(); err != nil {
				log.Printf("Error closing %s: %v", path, err)
			} else {
				log.Printf("Closed idle connection: %s", path)
			}
		}
		conn.mu.Unlock()
	}
}

// closeAll tanca totes les connexions, esperant les operacions en curs
func (p *connectionPool) closeAll() {
	for path, conn := range p.all() {
		conn.mu.Lock()
		if conn.db != nil {
			if err := conn.close(); err != nil {
				log.Printf("Error closing %s: %v", path, err)
			} else {
				log.Printf("Closed connection: %s", path)
			}
		}
		conn.mu.Unlock()
	}
}

// withDB executa una funció amb accés exclusiu a una BD existent
func withDB(path string, opts *skv.Options, fn func(*skv.SKV) error) error {
	conn := dbPool.lock(path)
	defer conn.mu.Unlock()

	// Sense aquesta comprovació, SKV crearia el fitxer
	if _, err := os.Stat(path); err != nil {
		conn.close()
		return err
	}

	// Una connexió oberta només es pot reutilitzar amb la mateixa contrasenya
	if conn.db != nil && (conn.opts.Encryption != opts.Encryption ||
		conn.opts.EncryptionPassword != opts.EncryptionPassword) {
		if err := conn.close(); err != nil {
			return err
		}
	}

	if conn.db == nil {
		db, err := skv.OpenWithOptions(path, opts)
		if err != nil {
			return err
		}
		conn.db = db
		conn.opts = opts
	}
	conn.lastUsed = time.Now()

	err := fn(conn.db)
	if err != nil && !errors.Is(err, skv.ErrKeyExists) && !errors.Is(err, skv.ErrKeyNotFound) {
		// Després d'una escriptura fallida pot ser necessari tornar a obrir la BD
		conn.close()
	}
	return err
}

// resolvePath valida el nom d'una base de dades i retorna la seva ruta absoluta,
// de manera que cada fitxer tingui una única connexió
func resolvePath(name string) (string, error) {
	if name == "" {
		return "", errors.New("Filename is required")
	}
	if !strings.HasSuffix(name, ".skv") {
		return "", errors.New("Only .skv files allowed")
	}
	if !filepath.IsAbs(name) {
		name = filepath.Join(baseDir, name)
	}
	return filepath.Clean(name), nil
}

// isAccessError indica si un error no té res a veure amb el contingut del fitxer
func isAccessError(err error) bool {
	return errorStatus(err) != http.StatusInternalServerError
}

func errorStatus(err error) int {
	switch {
	case errors.Is(err, skv.ErrWrongPassword), errors.Is(err, skv.ErrEncrypted):
		return http.StatusUnauthorized
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, skv.ErrKeyNotFound):
		return http.StatusNotFound
	case errors.Is(err, fs.ErrPermission):
		return http.StatusForbidden
	case errors.Is(err, skv.ErrLocked), errors.Is(err, skv.ErrKeyExists):
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

func sendError(c echo.Context, message string, err error) error {
	return c.String(errorStatus(err), message+": "+err.Error())
}

// Funció per obrir la URL en el navegador en mode aplicació (sense barra d'URL)
func openBrowser(url string) error {
	var cmd string
	var args []string

	switch runtime.GOOS {
	case "windows":
		// Intentar Chrome en mode app
		chromePath := findBrowser([]string{
			"C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe",
			"C:\\Program Files (x86)\\Google\\Chrome\\Application\\chrome.exe",
		})
		if chromePath != "" {
			cmd = chromePath
			args = []string{"--app=" + url, "--window-size=1400,900"}
		} else {
			// Fallback al navegador per defecte
			cmd = "cmd"
			args = []string{"/c", "start", url}
		}
	case "darwin": // macOS
		// Intentar Chrome/Chromium en mode app
		chromePath := findBrowser([]string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		})
		if chromePath != "" {
			cmd = chromePath
			args = []string{"--app=" + url, "--window-size=1400,900"}
		} else {
			// Fallback a open
			cmd = "open"
			args = []string{url}
		}
	default: // linux, freebsd, openbsd, netbsd
		// Intentar Chrome/Chromium en mode app (incloent Flatpak)
		chromePath := findBrowser([]string{
			"google-chrome",
			"chromium-browser",
			"chromium",
		})
		if chromePath != "" {
			// Si és Flatpak, usar comandament especial
			if chromePath == "flatpak" {
				cmd = "flatpak"
				args = []string{"run", "com.google.Chrome", "--app=" + url, "--window-size=1400,900"}
			} else {
				cmd = chromePath
				args = []string{"--app=" + url, "--window-size=1400,900"}
			}
		} else {
			// Fallback a xdg-open
			cmd = "xdg-open"
			args = []string{url}
		}
	}
	return exec.Command(cmd, args...).Start()
}

// findBrowser cerca un navegador en les rutes especificades
func findBrowser(paths []string) string {
	for _, path := range paths {
		// Per comandaments del sistema, usar LookPath
		if !strings.HasPrefix(path, "/") && !strings.Contains(path, ":\\") {
			if _, err := exec.LookPath(path); err == nil {
				return path
			}
		} else {
			// Per a rutes absolutes, comprovar si el fitxer existeix
			if _, err := os.Stat(path); err == nil {
				return path
			}
		}
	}

	// En Linux, comprovar si Chrome està instal·lat com a Flatpak
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("flatpak"); err == nil {
			// Comprovar si Google Chrome està instal·lat com a Flatpak
			cmd := exec.Command("flatpak", "list", "--app", "--columns=application")
			output, err := cmd.Output()
			if err == nil {
				apps := string(output)
				if strings.Contains(apps, "com.google.Chrome") {
					return "flatpak"
				}
			}
		}
	}

	return ""
}

// Pàgina principal
func indexHandler(c echo.Context) error {
	htmlContent := `
<!DOCTYPE html>
<html lang="en">
<head>
	<meta charset="UTF-8">
	<meta name="viewport" content="width=device-width, initial-scale=1.0">
	<title>SKV File Manager</title>
	<script src="https://cdn.tailwindcss.com"></script>
	<link rel="stylesheet" href="https://cdnjs.cloudflare.com/ajax/libs/font-awesome/6.5.1/css/all.min.css">
	<style>
		.card-hover { transition: all 0.3s ease; }
		.card-hover:hover { transform: translateY(-2px); box-shadow: 0 10px 25px rgba(0,0,0,0.1); }
		.item-hover { transition: all 0.2s ease; }
		.item-hover:hover { background-color: #eff6ff; transform: translateX(4px); }
		.btn-primary { transition: all 0.2s ease; }
		.btn-primary:hover { transform: scale(1.02); box-shadow: 0 4px 12px rgba(59, 130, 246, 0.3); }
		.stat-card { background: linear-gradient(135deg, #667eea 0%, #764ba2 100%); }
		#toast-container { position: fixed; top: 20px; right: 20px; z-index: 9999; pointer-events: none; }
		.toast { min-width: 300px; margin-bottom: 10px; padding: 12px 16px; border-radius: 8px; pointer-events: auto;
			box-shadow: 0 4px 12px rgba(0,0,0,0.15); display: flex; align-items: center; gap: 10px;
			animation: slideIn 0.3s ease-out; color: white; font-size: 14px; font-weight: 500; }
		.toast.success { background: linear-gradient(135deg, #10b981, #059669); }
		.toast.error { background: linear-gradient(135deg, #ef4444, #dc2626); }
		.toast.warning { background: linear-gradient(135deg, #f59e0b, #d97706); }
		.toast.info { background: linear-gradient(135deg, #3b82f6, #2563eb); }
		.toast span { white-space: pre-line; overflow-wrap: anywhere; }
		@keyframes slideOut { from { transform: translateX(0); opacity: 1; } to { transform: translateX(400px); opacity: 0; } }
		@keyframes slideIn { from { transform: translateX(400px); opacity: 0; } to { transform: translateX(0); opacity: 1; } }
	</style>
</head>
<body class="bg-gradient-to-br from-slate-50 to-slate-100 min-h-screen">
	<div id="toast-container"></div>
	<div class="container mx-auto px-4 py-3 max-w-7xl">
		<!-- Header -->
		<div class="bg-white rounded-xl shadow-sm border border-slate-200 p-3 mb-3">
			<div class="flex items-center justify-between">
				<div class="flex items-center gap-2">
					<div class="bg-gradient-to-br from-blue-500 to-indigo-600 p-2 rounded-lg">
						<i class="fas fa-database text-2xl text-white"></i>
					</div>
					<div>
						<h1 class="text-2xl font-bold text-slate-800">SKV File Manager</h1>
						<p class="text-sm text-slate-500">key-value database management</p>
					</div>
				</div>
				<div class="flex items-center gap-3">
					<!-- Encryption controls -->
					<div class="flex items-center gap-2 bg-purple-50 border-2 border-purple-200 rounded-lg px-3 py-2">
						<i class="fas fa-lock text-purple-600"></i>
						<select id="encryptionType" onchange="onEncryptionChange()" class="bg-transparent border-none text-sm font-medium text-purple-700 focus:outline-none cursor-pointer">
							<option value="none">No encryption</option>
							<option value="aes">AES-256</option>
							<option value="simplecipher">SimpleCipher</option>
						</select>
					</div>
					<div id="encryptionPasswordField" class="hidden">
						<input type="password" id="encryptionPassword" placeholder="Password" 
							class="px-3 py-2 text-sm border-2 border-amber-200 bg-amber-50 rounded-lg focus:ring-2 focus:ring-amber-500 focus:border-amber-500 outline-none transition">
						<button onclick="refreshWithEncryption()" class="ml-2 px-3 py-2 bg-gradient-to-r from-amber-500 to-orange-500 text-white text-sm font-medium rounded-lg hover:from-amber-600 hover:to-orange-600 shadow-sm transition">
							<i class="fas fa-sync-alt mr-1"></i>Refresh
						</button>
					</div>
					<button onclick="showNewDbModal()" class="btn-primary inline-flex items-center px-4 py-2 bg-gradient-to-r from-green-500 to-emerald-600 text-white text-sm font-medium rounded-lg hover:from-green-600 hover:to-emerald-700 shadow-md">
						<i class="fas fa-plus-circle mr-2"></i>
						New Database
					</button>
				</div>
			</div>
		</div>
		
		<!-- Files List Section -->
		<div class="bg-white rounded-xl shadow-sm border border-slate-200 mb-3 overflow-hidden">
			<div class="bg-gradient-to-r from-slate-50 to-slate-100 px-4 py-2 border-b border-slate-200">
				<div class="flex items-center justify-between">
					<div class="flex items-center gap-2 flex-1">
						<i class="fas fa-folder-open text-blue-500"></i>
						<div id="breadcrumb" class="flex items-center gap-1 text-sm text-slate-700 font-medium"></div>
						<button onclick="navigateTo('/')" class="ml-2 px-2.5 py-1 bg-slate-200 hover:bg-slate-300 rounded text-xs font-semibold text-slate-700 transition" title="Go to system root">
							<i class="fas fa-home mr-1"></i>/
						</button>
					</div>
					<button onclick="refreshFileList()" class="px-3 py-1.5 bg-blue-500 hover:bg-blue-600 text-white rounded-lg text-xs font-medium transition shadow-sm">
						<i class="fas fa-sync-alt mr-1"></i>Refresh
					</button>
				</div>
			</div>
			<div class="p-3">
				<div id="filesList" class="space-y-0.5"></div>
			</div>
		</div>

		<!-- Stats Section -->
		<div id="statsSection" class="hidden bg-white rounded-xl shadow-sm border border-slate-200 p-3 mb-3">
			<div class="flex items-center justify-between mb-2">
				<div class="flex items-center gap-2">
					<i class="fas fa-chart-bar text-indigo-600"></i>
					<h3 class="text-base font-semibold text-slate-800">Statistics</h3>
				</div>
				<div class="flex gap-2">
					<button onclick="showBackupModal()" class="btn-primary inline-flex items-center px-3 py-1.5 bg-gradient-to-r from-green-500 to-emerald-600 text-white text-sm font-medium rounded-lg hover:from-green-600 hover:to-emerald-700 shadow-md">
						<i class="fas fa-download mr-2"></i>
						Backup
					</button>
					<button onclick="showRestoreModal()" class="btn-primary inline-flex items-center px-3 py-1.5 bg-gradient-to-r from-blue-500 to-cyan-600 text-white text-sm font-medium rounded-lg hover:from-blue-600 hover:to-cyan-700 shadow-md">
						<i class="fas fa-upload mr-2"></i>
						Restore
					</button>
					<button onclick="compactDatabase()" class="btn-primary inline-flex items-center px-3 py-1.5 bg-gradient-to-r from-purple-500 to-violet-600 text-white text-sm font-medium rounded-lg hover:from-purple-600 hover:to-violet-700 shadow-md">
						<i class="fas fa-compress-alt mr-2"></i>
						Compact
					</button>
				</div>
			</div>
			<div id="statsGrid" class="grid grid-cols-2 sm:grid-cols-3 lg:grid-cols-6 gap-2"></div>
		</div>

		<!-- Records Section -->
		<div id="recordsSection" class="hidden bg-white rounded-xl shadow-sm border border-slate-200 overflow-hidden">
			<div class="bg-gradient-to-r from-slate-50 to-slate-100 p-3 border-b border-slate-200">
				<div class="flex items-center gap-2">
					<div class="flex-1 relative">
						<i class="fas fa-search absolute left-3 top-1/2 transform -translate-y-1/2 text-slate-400"></i>
						<input type="text" id="searchInput" placeholder="Search keys..." 
							class="w-full pl-10 pr-4 py-2 text-sm border border-slate-300 rounded-lg focus:ring-2 focus:ring-blue-500 focus:border-blue-500 outline-none">
					</div>
					<button onclick="showBulkInsertModal()" class="btn-primary inline-flex items-center px-3 py-2 bg-gradient-to-r from-indigo-500 to-purple-600 text-white text-sm font-medium rounded-lg hover:from-indigo-600 hover:to-purple-700 shadow-md">
						<i class="fas fa-layer-group mr-2"></i>
						Bulk Insert
					</button>
					<button onclick="showAddModal()" class="btn-primary inline-flex items-center px-4 py-2 bg-gradient-to-r from-green-500 to-emerald-600 text-white text-sm font-medium rounded-lg hover:from-green-600 hover:to-emerald-700 shadow-md">
						<i class="fas fa-plus-circle mr-2"></i>
						Add Record
					</button>
				</div>
			</div>
			<div id="recordsContent" class="overflow-x-auto"></div>
		</div>
	</div>

	<!-- New Database Modal -->
	<div id="newDbModal" class="hidden fixed inset-0 bg-black bg-opacity-50 flex items-center justify-center p-4 z-50 backdrop-blur-sm">
		<div class="bg-white rounded-2xl shadow-2xl max-w-md w-full transform transition-all">
			<div class="bg-gradient-to-r from-green-500 to-emerald-600 p-3 rounded-t-2xl">
				<div class="flex items-center justify-between">
					<div class="flex items-center gap-2 text-white">
						<i class="fas fa-plus-circle text-xl"></i>
						<h3 class="text-lg font-bold">New Database</h3>
					</div>
					<button onclick="closeNewDbModal()" class="text-white hover:text-green-100 transition">
						<i class="fas fa-times text-xl"></i>
					</button>
				</div>
			</div>
			<div class="p-4">
				<label class="block text-sm font-semibold text-slate-700 mb-1.5 flex items-center gap-2">
					<i class="fas fa-database text-blue-500"></i>
					Filename
				</label>
				<input type="text" id="newDbName" placeholder="exemple.skv" 
					class="w-full px-4 py-2 text-sm border-2 border-slate-200 rounded-lg focus:ring-2 focus:ring-green-500 focus:border-green-500 outline-none transition">
				<p class="mt-1.5 text-xs text-slate-500"><i class="fas fa-info-circle mr-1"></i>Filename must end with .skv</p>
			</div>
			<div class="flex justify-end gap-2 p-3 bg-slate-50 rounded-b-2xl border-t border-slate-200">
				<button onclick="closeNewDbModal()" class="px-4 py-2 text-sm font-medium text-slate-700 bg-white border-2 border-slate-300 rounded-lg hover:bg-slate-100 transition">
					<i class="fas fa-times mr-2"></i>Cancel
				</button>
				<button onclick="createNewDb()" class="px-4 py-2 text-sm font-medium text-white bg-gradient-to-r from-green-500 to-emerald-600 rounded-lg hover:from-green-600 hover:to-emerald-700 shadow-md transition">
					<i class="fas fa-check mr-2"></i>Create
				</button>
			</div>
		</div>
	</div>

	<!-- Add/Edit Modal -->
	<div id="editModal" class="hidden fixed inset-0 bg-black bg-opacity-50 flex items-center justify-center p-4 z-50 backdrop-blur-sm">
		<div class="bg-white rounded-2xl shadow-2xl max-w-2xl w-full max-h-[90vh] overflow-y-auto transform transition-all">
			<div class="bg-gradient-to-r from-blue-500 to-indigo-600 p-3 rounded-t-2xl">
				<div class="flex items-center justify-between">
					<div class="flex items-center gap-2 text-white">
						<i id="modalIcon" class="fas fa-edit text-xl"></i>
						<h3 id="modalTitle" class="text-lg font-bold">Edit Record</h3>
					</div>
					<button onclick="closeEditModal()" class="text-white hover:text-blue-100 transition">
						<i class="fas fa-times text-xl"></i>
					</button>
				</div>
			</div>
			<div class="p-4 space-y-3">
				<div>
					<label class="block text-sm font-semibold text-slate-700 mb-1.5 flex items-center gap-2">
						<i class="fas fa-key text-blue-500"></i>
						Key
					</label>
					<input type="text" id="editKey" 
						class="w-full px-4 py-2 text-sm border-2 border-slate-200 rounded-lg focus:ring-2 focus:ring-blue-500 focus:border-blue-500 outline-none transition font-mono">
				</div>
				<div>
					<label class="block text-sm font-semibold text-slate-700 mb-1.5 flex items-center gap-2">
						<i class="fas fa-file-alt text-indigo-500"></i>
						Value
					</label>
					<div class="flex gap-2 mb-2">
						<button id="textModeBtn" onclick="setEditMode('text')" 
							class="flex-1 px-3 py-1.5 text-xs font-semibold rounded-lg bg-slate-800 text-white shadow-md transition hover:bg-slate-700">
							<i class="fas fa-font mr-1"></i> Text
						</button>
						<button id="hexModeBtn" onclick="setEditMode('hex')" 
							class="flex-1 px-3 py-1.5 text-xs font-semibold rounded-lg bg-slate-200 text-slate-700 transition hover:bg-slate-300">
							<i class="fas fa-hashtag mr-1"></i> Hexadecimal
						</button>
					</div>
					<textarea id="editValue" rows="8" 
						class="w-full px-4 py-2 text-sm font-mono border-2 border-slate-200 rounded-lg focus:ring-2 focus:ring-blue-500 focus:border-blue-500 outline-none transition"></textarea>
					<div id="hexError" class="hidden mt-2 text-xs text-red-600 bg-red-50 border-l-4 border-red-500 p-2 rounded-r flex items-center gap-2">
						<i class="fas fa-exclamation-triangle"></i>
						<span id="hexErrorText"></span>
					</div>
				</div>
			</div>
			<div class="flex justify-end gap-2 p-3 bg-slate-50 rounded-b-2xl border-t border-slate-200">
				<button onclick="closeEditModal()" class="px-4 py-2 text-sm font-medium text-slate-700 bg-white border-2 border-slate-300 rounded-lg hover:bg-slate-100 transition">
					<i class="fas fa-times mr-2"></i>Cancel
				</button>
				<button onclick="saveEdit()" class="px-4 py-2 text-sm font-medium text-white bg-gradient-to-r from-blue-500 to-indigo-600 rounded-lg hover:from-blue-600 hover:to-indigo-700 shadow-md transition">
					<i class="fas fa-save mr-2"></i>Save
				</button>
			</div>
		</div>
	</div>

	<!-- Delete Confirmation Modal -->
	<div id="deleteModal" class="hidden fixed inset-0 bg-black bg-opacity-50 flex items-center justify-center p-4 z-50 backdrop-blur-sm">
		<div class="bg-white rounded-2xl shadow-2xl max-w-md w-full transform transition-all">
			<div class="bg-gradient-to-r from-red-500 to-rose-600 p-3 rounded-t-2xl">
				<div class="flex items-center gap-2 text-white">
					<i class="fas fa-exclamation-triangle text-xl"></i>
					<h3 class="text-lg font-bold">Confirmar Eliminació</h3>
				</div>
			</div>
			<div class="p-4">
				<div class="flex items-start gap-2 mb-3">
					<div class="flex-shrink-0 w-10 h-10 bg-red-100 rounded-full flex items-center justify-center">
						<i class="fas fa-trash-alt text-red-600 text-lg"></i>
					</div>
					<div class="flex-1">
						<p class="text-sm text-slate-700 mb-1.5">Are you sure you want to delete the key:</p>
						<p class="font-mono font-bold text-slate-900 bg-slate-100 px-2 py-1.5 rounded border-l-4 border-red-500">
							<span id="deleteKeyName"></span>
						</p>
					</div>
				</div>
				<div class="bg-amber-50 border-l-4 border-amber-500 p-2 rounded-r">
					<p class="text-xs text-amber-800 flex items-center gap-2">
						<i class="fas fa-info-circle"></i>
						This action cannot be undone
					</p>
				</div>
			</div>
			<div class="flex justify-end gap-2 p-3 bg-slate-50 rounded-b-2xl border-t border-slate-200">
				<button onclick="closeDeleteModal()" class="px-4 py-2 text-sm font-medium text-slate-700 bg-white border-2 border-slate-300 rounded-lg hover:bg-slate-100 transition">
					<i class="fas fa-times mr-2"></i>Cancel
				</button>
				<button onclick="confirmDelete()" class="px-4 py-2 text-sm font-medium text-white bg-gradient-to-r from-red-500 to-rose-600 rounded-lg hover:from-red-600 hover:to-rose-700 shadow-md transition">
					<i class="fas fa-trash mr-2"></i>Delete
				</button>
			</div>
		</div>
	</div>

	<!-- Bulk Insert Modal -->
	<div id="bulkInsertModal" class="hidden fixed inset-0 bg-black bg-opacity-50 flex items-center justify-center p-4 z-50 backdrop-blur-sm">
		<div class="bg-white rounded-2xl shadow-2xl max-w-4xl w-full max-h-[90vh] overflow-y-auto transform transition-all">
			<div class="bg-gradient-to-r from-indigo-500 to-purple-600 p-3 rounded-t-2xl">
				<div class="flex items-center justify-between">
					<div class="flex items-center gap-2 text-white">
						<i class="fas fa-layer-group text-xl"></i>
						<h3 class="text-lg font-bold">Bulk Insert Records</h3>
					</div>
					<button onclick="closeBulkInsertModal()" class="text-white hover:text-indigo-100 transition">
						<i class="fas fa-times text-xl"></i>
					</button>
				</div>
			</div>
			<div class="p-4 space-y-2">
				<div class="bg-blue-50 border-l-4 border-blue-500 p-3 rounded-r">
					<p class="text-sm text-blue-800 flex items-center gap-2">
						<i class="fas fa-info-circle"></i>
						<span>Add key-value pairs. Each line must have the format: <code class="bg-blue-100 px-2 py-1 rounded font-mono">key=value</code></span>
					</p>
				</div>
				<div id="bulkPairs" class="space-y-2">
					<div class="flex items-center gap-2 bulk-pair-row">
						<input type="text" placeholder="Key" class="flex-1 px-3 py-2 text-sm border-2 border-slate-200 rounded-lg focus:ring-2 focus:ring-indigo-500 focus:border-indigo-500 outline-none font-mono bulk-key">
						<span class="text-slate-400 font-bold">=</span>
						<input type="text" placeholder="Value" class="flex-1 px-3 py-2 text-sm border-2 border-slate-200 rounded-lg focus:ring-2 focus:ring-indigo-500 focus:border-indigo-500 outline-none font-mono bulk-value">
						<button onclick="removeBulkPair(this)" class="text-red-500 hover:text-red-700 hover:bg-red-50 p-2 rounded transition" title="Delete">
							<i class="fas fa-trash-alt"></i>
						</button>
					</div>
				</div>
				<button onclick="addBulkPair()" class="w-full py-2 text-sm font-medium text-indigo-600 bg-indigo-50 border-2 border-indigo-200 border-dashed rounded-lg hover:bg-indigo-100 transition">
					<i class="fas fa-plus mr-2"></i>Add more pairs
				</button>
			</div>
			<div class="flex justify-between items-center gap-2 p-3 bg-slate-50 rounded-b-2xl border-t border-slate-200">
				<div class="text-sm text-slate-600">
					<i class="fas fa-lightbulb text-amber-500 mr-1"></i>
					Tip: Press <kbd class="px-1.5 py-0.5 bg-white border border-slate-300 rounded text-xs">Enter</kbd> to quickly add more rows
				</div>
				<div class="flex gap-2">
					<button onclick="closeBulkInsertModal()" class="px-4 py-2 text-sm font-medium text-slate-700 bg-white border-2 border-slate-300 rounded-lg hover:bg-slate-100 transition">
						<i class="fas fa-times mr-2"></i>Cancel
					</button>
					<button onclick="saveBulkInsert()" class="px-4 py-2 text-sm font-medium text-white bg-gradient-to-r from-indigo-500 to-purple-600 rounded-lg hover:from-indigo-600 hover:to-purple-700 shadow-md transition">
						<i class="fas fa-save mr-2"></i>Insert All (<span id="bulkCount">1</span>)
					</button>
				</div>
			</div>
		</div>
	</div>

	<!-- Backup Modal -->
	<div id="backupModal" class="hidden fixed inset-0 bg-black bg-opacity-50 flex items-center justify-center p-4 z-50 backdrop-blur-sm">
		<div class="bg-white rounded-2xl shadow-2xl max-w-md w-full transform transition-all">
			<div class="bg-gradient-to-r from-green-500 to-emerald-600 p-3 rounded-t-2xl">
				<div class="flex items-center justify-between">
					<div class="flex items-center gap-2 text-white">
						<i class="fas fa-download text-xl"></i>
						<h3 class="text-lg font-bold">Crear Backup</h3>
					</div>
					<button onclick="closeBackupModal()" class="text-white hover:text-green-100 transition">
						<i class="fas fa-times text-xl"></i>
					</button>
				</div>
			</div>
			<div class="p-4">
				<div class="bg-blue-50 border-l-4 border-blue-500 p-3 rounded-r mb-3">
					<p class="text-sm text-blue-800 flex items-center gap-2">
						<i class="fas fa-info-circle"></i>
						<span>A backup copy will be created in JSON format with all current data.</span>
					</p>
				</div>
				<label class="block text-sm font-semibold text-slate-700 mb-1.5 flex items-center gap-2">
					<i class="fas fa-file-export text-green-500"></i>
					Backup filename
				</label>
				<input type="text" id="backupName" placeholder="backup.json" 
					class="w-full px-4 py-2 text-sm border-2 border-slate-200 rounded-lg focus:ring-2 focus:ring-green-500 focus:border-green-500 outline-none transition font-mono">
				<p class="mt-1.5 text-xs text-slate-500"><i class="fas fa-info-circle mr-1"></i>File will be downloaded automatically</p>
			</div>
			<div class="flex justify-end gap-2 p-3 bg-slate-50 rounded-b-2xl border-t border-slate-200">
				<button onclick="closeBackupModal()" class="px-4 py-2 text-sm font-medium text-slate-700 bg-white border-2 border-slate-300 rounded-lg hover:bg-slate-100 transition">
					<i class="fas fa-times mr-2"></i>Cancel
				</button>
				<button onclick="createBackup()" class="px-4 py-2 text-sm font-medium text-white bg-gradient-to-r from-green-500 to-emerald-600 rounded-lg hover:from-green-600 hover:to-emerald-700 shadow-md transition">
					<i class="fas fa-download mr-2"></i>Create Backup
				</button>
			</div>
		</div>
	</div>

	<!-- Restore Modal -->
	<div id="restoreModal" class="hidden fixed inset-0 bg-black bg-opacity-50 flex items-center justify-center p-4 z-50 backdrop-blur-sm">
		<div class="bg-white rounded-2xl shadow-2xl max-w-md w-full transform transition-all">
			<div class="bg-gradient-to-r from-blue-500 to-cyan-600 p-3 rounded-t-2xl">
				<div class="flex items-center justify-between">
					<div class="flex items-center gap-2 text-white">
						<i class="fas fa-upload text-xl"></i>
						<h3 class="text-lg font-bold">Restaurar Backup</h3>
					</div>
					<button onclick="closeRestoreModal()" class="text-white hover:text-blue-100 transition">
						<i class="fas fa-times text-xl"></i>
					</button>
				</div>
			</div>
			<div class="p-4">
				<div class="bg-amber-50 border-l-4 border-amber-500 p-3 rounded-r mb-3">
					<p class="text-sm text-amber-800 flex items-center gap-2">
						<i class="fas fa-exclamation-triangle"></i>
						<span>Existing keys with the same name will be overwritten. Keys not present in the backup will be maintained.</span>
					</p>
				</div>
				<label class="block text-sm font-semibold text-slate-700 mb-1.5 flex items-center gap-2">
					<i class="fas fa-file-import text-blue-500"></i>
					Select JSON file
				</label>
				<input type="file" id="restoreFile" accept=".json" 
					class="w-full px-4 py-2 text-sm border-2 border-slate-200 rounded-lg focus:ring-2 focus:ring-blue-500 focus:border-blue-500 outline-none transition">
				<p class="mt-1.5 text-xs text-slate-500"><i class="fas fa-info-circle mr-1"></i>Format: JSON generated with backup function</p>
			</div>
			<div class="flex justify-end gap-2 p-3 bg-slate-50 rounded-b-2xl border-t border-slate-200">
				<button onclick="closeRestoreModal()" class="px-4 py-2 text-sm font-medium text-slate-700 bg-white border-2 border-slate-300 rounded-lg hover:bg-slate-100 transition">
					<i class="fas fa-times mr-2"></i>Cancel
				</button>
				<button onclick="restoreBackup()" class="px-4 py-2 text-sm font-medium text-white bg-gradient-to-r from-blue-500 to-cyan-600 rounded-lg hover:from-blue-600 hover:to-cyan-700 shadow-md transition">
					<i class="fas fa-upload mr-2"></i>Restore
				</button>
			</div>
		</div>
	</div>

	<!-- Recover Modal -->
	<div id="recoverModal" class="hidden fixed inset-0 bg-black bg-opacity-50 flex items-center justify-center p-4 z-50 backdrop-blur-sm">
		<div class="bg-white rounded-2xl shadow-2xl max-w-md w-full transform transition-all">
			<div class="bg-gradient-to-r from-orange-500 to-red-600 p-3 rounded-t-2xl">
				<div class="flex items-center justify-between">
					<div class="flex items-center gap-2 text-white">
						<i class="fas fa-medkit text-xl"></i>
						<h3 class="text-lg font-bold">Recover Database</h3>
					</div>
					<button onclick="closeRecoverModal()" class="text-white hover:text-orange-100 transition">
						<i class="fas fa-times text-xl"></i>
					</button>
				</div>
			</div>
			<div class="p-4">
				<div class="bg-amber-50 border-l-4 border-amber-500 p-3 mb-4">
					<div class="flex items-start gap-2">
						<i class="fas fa-exclamation-triangle text-amber-600 mt-0.5"></i>
						<div class="text-sm text-amber-800">
							<strong>Warning:</strong> This operation scans the corrupted database byte by byte to recover valid records with correct CRC.
						</div>
					</div>
				</div>
				<label class="block text-sm font-semibold text-slate-700 mb-1.5 flex items-center gap-2">
					<i class="fas fa-database text-orange-500"></i>
					Recovered database name
				</label>
				<input type="text" id="recoverName" placeholder="recuperada.skv" 
					class="w-full px-4 py-2 text-sm border-2 border-slate-200 rounded-lg focus:ring-2 focus:ring-orange-500 focus:border-orange-500 outline-none transition">
				<p class="mt-1.5 text-xs text-slate-500"><i class="fas fa-info-circle mr-1"></i>Current database is considered corrupted and will be attempted to recover</p>
			</div>
			<div class="flex justify-end gap-2 p-3 bg-slate-50 rounded-b-2xl border-t border-slate-200">
				<button onclick="closeRecoverModal()" class="px-4 py-2 text-sm font-medium text-slate-700 bg-white border-2 border-slate-300 rounded-lg hover:bg-slate-100 transition">
					<i class="fas fa-times mr-2"></i>Cancel
				</button>
				<button onclick="recoverDatabase()" class="px-4 py-2 text-sm font-medium text-white bg-gradient-to-r from-orange-500 to-red-600 rounded-lg hover:from-orange-600 hover:to-red-700 shadow-md transition">
					<i class="fas fa-medkit mr-2"></i>Recover
				</button>
			</div>
		</div>
	</div>

	<script>
		let allRecords = [];
		let shownRecords = []; // The ones that match the search
		let currentFileName = null;
		let currentPath = '';
		let editMode = 'text';
		let editingRecord = null;
		let editCRLF = false; // The text being edited uses Windows line endings
		let isAddMode = false;
		let deletingRecord = null;
		let currentPage = 0;
		const pageSize = 50;

		// Toast notification system
		function showToast(message, type = 'info') {
			const container = document.getElementById('toast-container');
			const toast = document.createElement('div');
			const icons = {
				success: 'fa-check-circle',
				error: 'fa-exclamation-circle',
				warning: 'fa-exclamation-triangle',
				info: 'fa-info-circle'
			};
			
			toast.className = 'toast ' + type;
			toast.innerHTML = '<i class="fas ' + (icons[type] || icons.info) + '"></i><span>' + escapeHtml(message) + '</span>';
			container.appendChild(toast);
			
			setTimeout(function() {
				toast.style.animation = 'slideOut 0.3s ease-in forwards';
				setTimeout(function() { toast.remove(); }, 300);
			}, 3000);
		}

		// Load file list on page load
		window.addEventListener('DOMContentLoaded', function() {
			refreshFileList();
			
			// Start heartbeat to keep server alive
			const clientId = Date.now().toString(36) + Math.random().toString(36).slice(2);
			function heartbeat() {
				fetch('/api/heartbeat?id=' + clientId, { method: 'POST' }).catch(function() {
					// Server might be down, ignore errors
				});
			}
			heartbeat();
			setInterval(heartbeat, 3000); // Send heartbeat every 3 seconds
			window.addEventListener('pageshow', function(e) {
				if (e.persisted) heartbeat();
			});
			// Tell the server that this page is closed
			window.addEventListener('pagehide', function() {
				navigator.sendBeacon('/api/bye?id=' + clientId);
			});
			
			// Add keyboard support for bulk insert
			document.addEventListener('keydown', function(e) {
				const bulkModal = document.getElementById('bulkInsertModal');
				if (!bulkModal.classList.contains('hidden')) {
					const target = e.target;
					if (e.key === 'Enter' && (target.classList.contains('bulk-key') || target.classList.contains('bulk-value'))) {
						e.preventDefault();
						addBulkPair();
					}
				}
			});
		});

		async function refreshFileList() {
			try {
				const response = await fetch('/api/files?path=' + encodeURIComponent(currentPath));
				if (!response.ok) {
					throw new Error(await response.text());
				}
				const data = await response.json();
				updateBreadcrumb();
				displayFilesList(data);
			} catch (error) {
				showToast('Error loading files: ' + error.message, 'error');
			}
		}

		function updateBreadcrumb() {
			const breadcrumb = document.getElementById('breadcrumb');
			
			if (!currentPath || currentPath === '.' || currentPath === '') {
				breadcrumb.innerHTML = '<span class="font-semibold text-slate-800"><i class="fas fa-folder-open mr-1.5 text-blue-500"></i>current directory</span>';
				return;
			}
			
			if (currentPath === '/') {
				breadcrumb.innerHTML = '<span class="font-semibold text-slate-800"><i class="fas fa-server mr-1.5 text-indigo-500"></i>system root</span>';
				return;
			}
			
			const parts = currentPath.split('/').filter(p => p);
			let html = '';
			
			if (currentPath.startsWith('/')) {
				html = '<button onclick="navigateTo(\'/\')" class="hover:text-blue-600 transition"><i class="fas fa-home"></i></button>';
			} else {
				html = '<button onclick="navigateTo(\'\')" class="hover:text-blue-600 transition"><i class="fas fa-dot-circle"></i></button>';
			}
			
			let path = currentPath.startsWith('/') ? '' : '';
			
			parts.forEach((part, idx) => {
				if (currentPath.startsWith('/')) {
					path += '/' + part;
				} else {
					path += (path ? '/' : '') + part;
				}
				html += ' <i class="fas fa-chevron-right text-xs text-slate-400 mx-1"></i> ';
				if (idx === parts.length - 1) {
					html += '<span class="font-semibold text-slate-800">' + escapeHtml(part) + '</span>';
				} else {
					html += '<button data-path="' + escapeHtml(path) + '" onclick="navigateTo(this.dataset.path)" class="hover:text-blue-600 transition">' + escapeHtml(part) + '</button>';
				}
			});
			
			breadcrumb.innerHTML = html;
		}

		function navigateTo(path) {
			currentPath = path;
			refreshFileList();
		}

		function displayFilesList(data) {
			const container = document.getElementById('filesList');
			if (data.files.length === 0 && data.folders.length === 0) {
				container.innerHTML = '<div class="text-center py-8"><i class="fas fa-inbox text-4xl text-slate-300 mb-3"></i><p class="text-sm text-slate-500">No files or folders found</p><p class="text-xs text-slate-400 mt-1">Create a new database to get started</p></div>';
				return;
			}
			
			let html = '';
			
			// Show folders first
			data.folders.forEach(folder => {
				let newPath;
				if (!currentPath || currentPath === '.' || currentPath === '') {
					newPath = folder.name;
				} else if (currentPath === '/') {
					newPath = '/' + folder.name;
				} else {
					newPath = currentPath + '/' + folder.name;
				}
				html += '<div class="item-hover flex items-center gap-3 p-3 rounded-lg cursor-pointer border border-transparent hover:border-blue-200" data-path="' + escapeHtml(newPath) + '" onclick="navigateTo(this.dataset.path)">';
				html += '<i class="fas fa-folder text-xl text-blue-500"></i>';
				html += '<span class="flex-1 text-sm text-blue-700 font-medium">' + escapeHtml(folder.name) + '</span>';
				html += '<i class="fas fa-chevron-right text-xs text-slate-400"></i>';
				html += '</div>';
			});
			
			// Show files
			data.files.forEach(file => {
				let fullPath;
				if (!currentPath || currentPath === '.' || currentPath === '') {
					fullPath = file.name;
				} else if (currentPath === '/') {
					fullPath = '/' + file.name;
				} else {
					fullPath = currentPath + '/' + file.name;
				}
				const isActive = currentFileName === fullPath;
				html += '<div class="item-hover flex items-center gap-2 p-2 rounded-lg border ' + (isActive ? 'border-blue-300 bg-blue-50' : 'border-transparent') + '">';
				html += '<i class="fas fa-database text-lg ' + (isActive ? 'text-blue-600' : 'text-slate-400') + '"></i>';
				html += '<button data-path="' + escapeHtml(fullPath) + '" onclick="openFile(this.dataset.path)" class="flex-1 text-left text-sm ' + (isActive ? 'font-semibold text-blue-700' : 'text-slate-700') + '">' + escapeHtml(file.name) + '</button>';
				html += '<span class="text-xs text-slate-500 font-medium px-2 py-1 bg-slate-100 rounded">' + formatBytes(file.size) + '</span>';
				html += '<button data-path="' + escapeHtml(fullPath) + '" onclick="deleteFile(this.dataset.path)" class="text-red-500 hover:text-red-700 hover:bg-red-50 p-2 rounded transition" title="Delete file"><i class="fas fa-trash-alt"></i></button>';
				html += '</div>';
			});
			container.innerHTML = html;
		}

	async function openFile(filename) {
		currentFileName = filename;
		document.getElementById('searchInput').value = '';
		currentPage = 0;
		await loadFile();
		await refreshFileList();
	}

		async function deleteFile(filename) {
			if (!confirm('Are you sure you want to delete the file ' + filename + '?')) return;
			
			try {
				const response = await fetch('/api/files?file=' + encodeURIComponent(filename), {
					method: 'DELETE'
				});
				if (!response.ok) {
					throw new Error(await response.text());
				}
				if (currentFileName === filename) {
					currentFileName = null;
					document.getElementById('statsSection').classList.add('hidden');
					document.getElementById('recordsSection').classList.add('hidden');
				}
				showToast('File deleted successfully!', 'success');
				await refreshFileList();
			} catch (error) {
				showToast('Error deleting file: ' + error.message, 'error');
			}
		}

		function onEncryptionChange() {
			const encType = document.getElementById('encryptionType').value;
			const passwordField = document.getElementById('encryptionPasswordField');
			
			if (encType === 'none') {
				passwordField.classList.add('hidden');
				document.getElementById('encryptionPassword').value = '';
			} else {
				passwordField.classList.remove('hidden');
			}
		}

		// Encryption parameters to add to a request
		function encryptionParams() {
			const encryption = document.getElementById('encryptionType').value;
			if (encryption === 'none') return {};
			return { encryption: encryption, password: document.getElementById('encryptionPassword').value };
		}

		// Form with the current file, the encryption parameters and other fields
		function buildForm(fields) {
			const formData = new FormData();
			const all = Object.assign({ filename: currentFileName }, encryptionParams(), fields);
			for (const name in all) {
				formData.append(name, all[name]);
			}
			return formData;
		}

		async function refreshWithEncryption() {
			if (currentFileName && await loadFile()) {
				showToast('Data refreshed with encryption options', 'success');
			}
		}

	async function loadFile() {
		if (!currentFileName) return false;

		try {
			document.getElementById('recordsContent').innerHTML = '<div class="text-center py-10"><div class="inline-block animate-spin rounded-full h-12 w-12 border-4 border-blue-200 border-t-blue-600"></div><p class="mt-4 text-sm text-slate-600"><i class="fas fa-cog fa-spin mr-2"></i>Loading records...</p></div>';
			document.getElementById('recordsSection').classList.remove('hidden');

			const response = await fetch('/api/parse', {
				method: 'POST',
				body: buildForm({ file: currentFileName })
			});
			if (!response.ok) {
				throw new Error(await response.text());
			}

			const data = await response.json();
			displayData(data);
			return true;
		} catch (error) {
			showToast('Error: ' + error.message, 'error');
			document.getElementById('statsSection').classList.add('hidden');
			document.getElementById('recordsSection').classList.add('hidden');
			return false;
		}
	}

	// Show the records that match the search
	function applySearch() {
		const searchTerm = document.getElementById('searchInput').value.toLowerCase();
		shownRecords = allRecords.filter(r => r.key.toLowerCase().includes(searchTerm));
		displayRecords();
	}

	document.getElementById('searchInput').addEventListener('input', function() {
		currentPage = 0; // Reset to first page on search
		applySearch();
	});

		function displayData(data) {
			const statsGrid = document.getElementById('statsGrid');
			document.getElementById('corruptedWarning')?.remove(); // From the previous load
			
			// Comprovar si la base de dades està corrupta
			if (data.stats.corrupted) {
				statsGrid.innerHTML = ` + "`" + `
					<div class="col-span-full flex flex-col items-center justify-center py-8 px-4">
						<div class="bg-gradient-to-br from-red-500 to-red-600 rounded-lg p-6 text-white shadow-xl max-w-2xl w-full">
							<div class="flex items-center gap-3 mb-4">
								<i class="fas fa-exclamation-triangle text-4xl"></i>
								<div class="flex-1">
									<div class="text-xl font-bold">Corrupted Database</div>
									<div class="text-sm opacity-90 mt-1">Cannot read data correctly</div>
								</div>
							</div>
							<div class="text-xs bg-red-700 bg-opacity-50 rounded p-3 mb-4 font-mono break-all">${escapeHtml(data.stats.error)}</div>
							<div class="text-sm mb-4"><i class="fas fa-hdd mr-2"></i>File size: ${formatBytes(data.stats.file_size)}</div>
							<div class="flex justify-center">
								<button onclick="showRecoverModal()" class="px-6 py-3 bg-white text-red-600 font-bold text-lg rounded-lg hover:bg-red-50 transition shadow-md">
									<i class="fas fa-medkit mr-2"></i>Recover Database
								</button>
							</div>
						</div>
					</div>
				` + "`" + `;
				document.getElementById('statsSection').classList.remove('hidden');
				document.getElementById('recordsSection').classList.add('hidden');
				return;
			}
			
			statsGrid.innerHTML = ` + "`" + `
				<div class="bg-gradient-to-br from-blue-500 to-blue-600 rounded-lg p-3 text-white shadow-md">
					<div class="flex items-center gap-2 mb-1.5">
						<i class="fas fa-list-ul"></i>
						<div class="text-xs font-medium opacity-90">Records</div>
					</div>
					<div class="text-2xl font-bold">${data.stats.active_records}</div>
				</div>
				<div class="bg-gradient-to-br from-red-500 to-red-600 rounded-lg p-3 text-white shadow-md">
					<div class="flex items-center gap-2 mb-1.5">
						<i class="fas fa-trash"></i>
						<div class="text-xs font-medium opacity-90">Deleted</div>
					</div>
					<div class="text-2xl font-bold">${data.stats.deleted_records}</div>
				</div>
				<div class="bg-gradient-to-br from-purple-500 to-purple-600 rounded-lg p-3 text-white shadow-md">
					<div class="flex items-center gap-2 mb-1.5">
						<i class="fas fa-hdd"></i>
						<div class="text-xs font-medium opacity-90">Size</div>
					</div>
					<div class="text-2xl font-bold">${formatBytes(data.stats.file_size)}</div>
				</div>
				<div class="bg-gradient-to-br from-green-500 to-green-600 rounded-lg p-3 text-white shadow-md">
					<div class="flex items-center gap-2 mb-1.5">
						<i class="fas fa-tachometer-alt"></i>
						<div class="text-xs font-medium opacity-90">Efficiency</div>
					</div>
					<div class="text-2xl font-bold">${data.stats.efficiency.toFixed(2)}%</div>
				</div>
				<div class="bg-gradient-to-br from-orange-500 to-orange-600 rounded-lg p-3 text-white shadow-md">
					<div class="flex items-center gap-2 mb-1.5">
						<i class="fas fa-exclamation-triangle"></i>
						<div class="text-xs font-medium opacity-90">Wasted</div>
					</div>
					<div class="text-2xl font-bold">${data.stats.wasted_percent.toFixed(2)}%</div>
			</div>
			<div class="bg-gradient-to-br from-indigo-500 to-indigo-600 rounded-lg p-3 text-white shadow-md">
				<div class="flex items-center gap-2 mb-1.5">
					<i class="fas fa-chart-line"></i>
					<div class="text-xs font-medium opacity-90">Avg Value</div>
				</div>
				<div class="text-2xl font-bold">${data.stats.average_data_size.toFixed(2)} B</div>
			</div>
		` + "`" + `;
		document.getElementById('statsSection').classList.remove('hidden');			allRecords = data.records;
			
			// Show warning if there are corrupted records
			const recordsSection = document.getElementById('recordsSection');
			if (data.stats.corrupted_count && data.stats.corrupted_count > 0) {
				const warningDiv = document.createElement('div');
				warningDiv.id = 'corruptedWarning';
				warningDiv.className = 'bg-yellow-50 border-l-4 border-yellow-400 p-4 mb-4';
				warningDiv.innerHTML = ` + "`" + `
					<div class="flex items-start">
						<i class="fas fa-exclamation-triangle text-yellow-400 mt-1 mr-3"></i>
						<div class="flex-1">
							<h3 class="text-sm font-bold text-yellow-800">
								Corrupted Records Detected
							</h3>
							<div class="mt-2 text-sm text-yellow-700">
								<p class="mb-2">${data.stats.corrupted_count} record(s) could not be read due to corruption:</p>
								<div class="font-mono text-xs bg-yellow-100 rounded p-2">
									${escapeHtml(data.stats.corrupted_keys.join(', '))}
								</div>
								<p class="mt-2">
									These records have invalid data format and cannot be accessed. 
									Consider running database recovery to fix this issue.
								</p>
							</div>
						</div>
					</div>
				` + "`" + `;
				
				// Insert warning before records content
				const recordsContent = document.getElementById('recordsContent');
				recordsContent.parentNode.insertBefore(warningDiv, recordsContent);
			}
			
			applySearch();
		}

	function displayRecords() {
		const records = shownRecords;
		const content = document.getElementById('recordsContent');
		
		if (records.length === 0) {
			content.innerHTML = '<div class="text-center py-8"><i class="fas fa-inbox text-4xl text-slate-300 mb-3"></i><p class="text-sm text-slate-500">No records found</p></div>';
			return;
		}

		// Calculate pagination
		const totalPages = Math.ceil(records.length / pageSize);
		currentPage = Math.min(currentPage, totalPages - 1); // The last page may have disappeared
		const start = currentPage * pageSize;
		const end = Math.min(start + pageSize, records.length);
		const pageRecords = records.slice(start, end);

		let html = '<table class="min-w-full divide-y divide-slate-200"><thead class="bg-gradient-to-r from-slate-50 to-slate-100"><tr>';
		html += '<th class="px-4 py-2 text-left text-xs font-bold text-slate-700 uppercase tracking-wider"><i class="fas fa-key mr-2 text-blue-500"></i>Key</th>';
		html += '<th class="px-4 py-2 text-left text-xs font-bold text-slate-700 uppercase tracking-wider w-24"><i class="fas fa-tag mr-2 text-green-500"></i>Type</th>';
		html += '<th class="px-4 py-2 text-left text-xs font-bold text-slate-700 uppercase tracking-wider w-28"><i class="fas fa-weight-hanging mr-2 text-purple-500"></i>Size</th>';
		html += '<th class="px-4 py-2 text-left text-xs font-bold text-slate-700 uppercase tracking-wider"><i class="fas fa-file-alt mr-2 text-indigo-500"></i>Value</th>';
		html += '<th class="px-4 py-2 text-center text-xs font-bold text-slate-700 uppercase tracking-wider w-36"><i class="fas fa-cog mr-2 text-slate-500"></i>Actions</th>';
		html += '</tr></thead><tbody class="bg-white divide-y divide-slate-200">';

		pageRecords.forEach((record, idx) => {
			const actualIdx = start + idx; // Use actual index for editing
			const badge = record.is_text 
				? '<span class="inline-flex items-center gap-1 px-2.5 py-1 text-xs font-semibold bg-green-100 text-green-800 rounded-full"><i class="fas fa-font"></i> Text</span>' 
				: '<span class="inline-flex items-center gap-1 px-2.5 py-1 text-xs font-semibold bg-orange-100 text-orange-800 rounded-full"><i class="fas fa-file-code"></i> Binary</span>';
			
			let displayValue = record.value;
			if (displayValue.length > 100) {
				displayValue = displayValue.substring(0, 100) + '...';
			}
			displayValue = escapeHtml(displayValue);

			html += '<tr class="hover:bg-blue-50 transition">';
			html += '<td class="px-4 py-2 text-sm font-semibold text-slate-900">' + escapeHtml(record.key) + '</td>';
			html += '<td class="px-4 py-2 text-sm">' + badge + '</td>';
			html += '<td class="px-4 py-2"><span class="text-xs text-slate-600 font-medium px-2 py-1 bg-slate-100 rounded">' + formatBytes(record.value_size) + '</span></td>';
			html += '<td class="px-4 py-2"><div class="text-sm font-mono text-slate-700 break-all">' + displayValue + '</div></td>';
			html += '<td class="px-4 py-2 text-center">';
			html += '<div class="flex items-center justify-center gap-2">';
			html += '<button onclick="editRecord(' + actualIdx + ')" class="inline-flex items-center gap-1 px-3 py-1.5 text-xs font-medium text-blue-700 bg-blue-50 hover:bg-blue-100 rounded-lg transition"><i class="fas fa-edit"></i> Edit</button>';
			html += '<button onclick="showDeleteModal(' + actualIdx + ')" class="inline-flex items-center gap-1 px-3 py-1.5 text-xs font-medium text-red-700 bg-red-50 hover:bg-red-100 rounded-lg transition"><i class="fas fa-trash"></i> Delete</button>';
			html += '</div>';
			html += '</td>';
			html += '</tr>';
		});

		html += '</tbody></table>';
		
		// Add pagination controls
		if (totalPages > 1) {
			html += '<div class="flex items-center justify-between px-4 py-3 bg-slate-50 border-t border-slate-200">';
			html += '<div class="text-sm text-slate-600">';
			html += 'Showing ' + (start + 1) + ' to ' + end + ' of ' + records.length + ' records';
			html += '</div>';
			html += '<div class="flex gap-2">';
			
			// Previous button
			if (currentPage > 0) {
				html += '<button onclick="changePage(' + (currentPage - 1) + ')" class="px-3 py-1.5 text-sm font-medium text-blue-700 bg-blue-50 hover:bg-blue-100 rounded-lg transition">';
				html += '<i class="fas fa-chevron-left mr-1"></i> Previous';
				html += '</button>';
			}
			
			// Page numbers
			const maxButtons = 5;
			let startPage = Math.max(0, currentPage - Math.floor(maxButtons / 2));
			let endPage = Math.min(totalPages, startPage + maxButtons);
			
			if (endPage - startPage < maxButtons) {
				startPage = Math.max(0, endPage - maxButtons);
			}
			
			for (let i = startPage; i < endPage; i++) {
				const activeClass = i === currentPage 
					? 'bg-blue-600 text-white' 
					: 'text-slate-700 bg-white hover:bg-slate-100';
				html += '<button onclick="changePage(' + i + ')" class="px-3 py-1.5 text-sm font-medium ' + activeClass + ' rounded-lg transition border border-slate-300">';
				html += (i + 1);
				html += '</button>';
			}
			
			// Next button
			if (currentPage < totalPages - 1) {
				html += '<button onclick="changePage(' + (currentPage + 1) + ')" class="px-3 py-1.5 text-sm font-medium text-blue-700 bg-blue-50 hover:bg-blue-100 rounded-lg transition">';
				html += 'Next <i class="fas fa-chevron-right ml-1"></i>';
				html += '</button>';
			}
			
			html += '</div></div>';
		}
		
		content.innerHTML = html;
	}

	function changePage(page) {
		currentPage = page;
		displayRecords();
	}

		function showNewDbModal() {
			document.getElementById('newDbName').value = '';
			document.getElementById('newDbModal').classList.remove('hidden');
		}

		function closeNewDbModal() {
			document.getElementById('newDbModal').classList.add('hidden');
		}

		async function createNewDb() {
			const name = document.getElementById('newDbName').value.trim();
			if (!name) {
				showToast('Please enter a database name', 'error');
				return;
			}

			if (!name.endsWith('.skv')) {
				showToast('Database name must end with .skv', 'error');
				return;
			}

			try {
				let fullPath;
				if (!currentPath || currentPath === '.' || currentPath === '') {
					fullPath = name;
				} else if (currentPath === '/') {
					fullPath = '/' + name;
				} else {
					fullPath = currentPath + '/' + name;
				}
				const response = await fetch('/api/create', {
					method: 'POST',
					headers: { 'Content-Type': 'application/json' },
					body: JSON.stringify(Object.assign({ name: fullPath }, encryptionParams()))
				});

				if (!response.ok) {
					throw new Error(await response.text());
				}

				currentFileName = fullPath;
				currentPage = 0;
				document.getElementById('searchInput').value = '';
				
				closeNewDbModal();
				showToast('Database created successfully!', 'success');
				await refreshFileList();
				await loadFile();
			} catch (error) {
				showToast('Error creating database: ' + error.message, 'error');
			}
		}

		function showAddModal() {
			isAddMode = true;
			editingRecord = null;
			editCRLF = false;
			document.getElementById('modalTitle').textContent = 'Add Record';
			document.getElementById('modalIcon').className = 'fas fa-plus-circle text-2xl';
			document.getElementById('editKey').value = '';
			document.getElementById('editKey').readOnly = false;
			document.getElementById('editValue').value = '';
			showEditMode('text');
			document.getElementById('editModal').classList.remove('hidden');
		}

		function editRecord(idx) {
			isAddMode = false;
			const record = shownRecords[idx];
			editingRecord = record;
			document.getElementById('modalTitle').textContent = 'Edit Record';
			document.getElementById('modalIcon').className = 'fas fa-edit text-2xl';
			document.getElementById('editKey').value = record.key;
			document.getElementById('editKey').readOnly = true;
			// Binary values would be damaged if they were edited as text
			const text = record.is_text ? hexToText(record.hex_value) : null;
			document.getElementById('editValue').value = text !== null ? text : record.hex_value;
			showEditMode(text !== null ? 'text' : 'hex');
			document.getElementById('editModal').classList.remove('hidden');
		}

		function closeEditModal() {
			document.getElementById('editModal').classList.add('hidden');
			document.getElementById('hexError').classList.add('hidden');
		}

		// Highlight the button of the current mode
		function showEditMode(mode) {
			editMode = mode;
			const active = 'flex-1 px-3 py-1.5 text-xs font-semibold rounded-lg bg-slate-800 text-white shadow-md transition hover:bg-slate-700';
			const inactive = 'flex-1 px-3 py-1.5 text-xs font-semibold rounded-lg bg-slate-200 text-slate-700 transition hover:bg-slate-300';
			document.getElementById('textModeBtn').className = mode === 'text' ? active : inactive;
			document.getElementById('hexModeBtn').className = mode === 'hex' ? active : inactive;
			document.getElementById('hexError').classList.add('hidden');
		}

		function showHexError(message) {
			document.getElementById('hexErrorText').textContent = message;
			document.getElementById('hexError').classList.remove('hidden');
		}

		// Change the mode, converting what is being edited
		function setEditMode(mode) {
			if (mode === editMode) return;
			const valueEl = document.getElementById('editValue');
			const hex = editedHex();
			if (hex === null) return;

			if (mode === 'hex') {
				valueEl.value = hex;
			} else {
				const text = hexToText(hex);
				if (text === null) {
					showHexError('This value cannot be edited as text');
					return;
				}
				valueEl.value = text;
			}
			showEditMode(mode);
		}

		// Value being edited, in hexadecimal, or null if it is not valid
		function editedHex() {
			const value = document.getElementById('editValue').value;
			if (editMode === 'text') {
				return textToHex(editCRLF ? value.replace(/\n/g, '\r\n') : value);
			}
			const hex = value.replace(/\s/g, '');
			if (!/^([0-9a-fA-F]{2})*$/.test(hex)) {
				showHexError('Format hexadecimal invàlid');
				return null;
			}
			return hex;
		}

		function textToHex(text) {
			return Array.from(new TextEncoder().encode(text), b => b.toString(16).padStart(2, '0')).join('');
		}

		// Returns null if the text area would not keep the exact content. Also sets
		// editCRLF, because text areas convert all line endings to \n
		function hexToText(hex) {
			const bytes = new Uint8Array(hex.length / 2);
			for (let i = 0; i < bytes.length; i++) {
				bytes[i] = parseInt(hex.substr(i * 2, 2), 16);
			}
			let text;
			try {
				text = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(bytes);
			} catch (error) {
				return null;
			}
			const unix = text.replace(/\r\n/g, '\n');
			const crlf = unix !== text;
			if (unix.includes('\r') || (crlf && unix.replace(/\n/g, '\r\n') !== text)) {
				return null; // Mixed line endings
			}
			editCRLF = crlf;
			return unix;
		}

		async function saveEdit() {
			// The key of an existing record is used as it is
			const keyHex = isAddMode ? textToHex(document.getElementById('editKey').value.trim()) : editingRecord.key_hex;
			if (!keyHex) {
				showToast('Key cannot be empty', 'error');
				return;
			}

			const valueHex = editedHex();
			if (valueHex === null) return;

			// Always in hexadecimal, because forms change the line endings of text
			const formData = buildForm({ key_hex: keyHex, value: valueHex, is_hex: 'true' });
			const endpoint = isAddMode ? '/api/add' : '/api/update';

			try {
				const response = await fetch(endpoint, {
					method: 'POST',
					body: formData
				});

				if (!response.ok) {
					throw new Error(await response.text());
				}
				
				closeEditModal();
				showToast(isAddMode ? 'Record added successfully!' : 'Record updated successfully!', 'success');
				await loadFile();
			} catch (error) {
				showToast('Error saving: ' + error.message, 'error');
			}
		}

		function showDeleteModal(idx) {
			deletingRecord = shownRecords[idx];
			document.getElementById('deleteKeyName').textContent = deletingRecord.key;
			document.getElementById('deleteModal').classList.remove('hidden');
		}

		function closeDeleteModal() {
			document.getElementById('deleteModal').classList.add('hidden');
			deletingRecord = null;
		}

		async function confirmDelete() {
			if (!deletingRecord) return;

			const formData = buildForm({ key_hex: deletingRecord.key_hex });

			try {
				const response = await fetch('/api/delete', {
					method: 'POST',
					body: formData
				});

				if (!response.ok) {
					throw new Error(await response.text());
				}
				
				closeDeleteModal();
				showToast('Record deleted successfully!', 'success');
				await loadFile();
			} catch (error) {
				showToast('Error deleting: ' + error.message, 'error');
			}
		}

		// Bulk insert functions
		function showBulkInsertModal() {
			if (!currentFileName) {
				showToast('Please select a database first', 'error');
				return;
			}
			document.getElementById('bulkInsertModal').classList.remove('hidden');
			resetBulkForm();
			updateBulkCount();
		}

		function closeBulkInsertModal() {
			document.getElementById('bulkInsertModal').classList.add('hidden');
		}

		function resetBulkForm() {
			const container = document.getElementById('bulkPairs');
			container.innerHTML = ` + "`" + `
				<div class="flex items-center gap-3 bulk-pair-row">
					<input type="text" placeholder="Key" class="flex-1 px-4 py-2.5 text-sm border-2 border-slate-200 rounded-lg focus:ring-2 focus:ring-indigo-500 focus:border-indigo-500 outline-none font-mono bulk-key">
					<span class="text-slate-400 font-bold">=</span>
					<input type="text" placeholder="Value" class="flex-1 px-4 py-2.5 text-sm border-2 border-slate-200 rounded-lg focus:ring-2 focus:ring-indigo-500 focus:border-indigo-500 outline-none font-mono bulk-value">
					<button onclick="removeBulkPair(this)" class="text-red-500 hover:text-red-700 hover:bg-red-50 p-2 rounded transition" title="Delete">
						<i class="fas fa-trash-alt"></i>
					</button>
				</div>
			` + "`" + `;
		}

		function addBulkPair() {
			const container = document.getElementById('bulkPairs');
			const newRow = document.createElement('div');
			newRow.className = 'flex items-center gap-3 bulk-pair-row';
			newRow.innerHTML = ` + "`" + `
				<input type="text" placeholder="Key" class="flex-1 px-4 py-2.5 text-sm border-2 border-slate-200 rounded-lg focus:ring-2 focus:ring-indigo-500 focus:border-indigo-500 outline-none font-mono bulk-key">
				<span class="text-slate-400 font-bold">=</span>
				<input type="text" placeholder="Value" class="flex-1 px-4 py-2.5 text-sm border-2 border-slate-200 rounded-lg focus:ring-2 focus:ring-indigo-500 focus:border-indigo-500 outline-none font-mono bulk-value">
				<button onclick="removeBulkPair(this)" class="text-red-500 hover:text-red-700 hover:bg-red-50 p-2 rounded transition" title="Delete">
					<i class="fas fa-trash-alt"></i>
				</button>
			` + "`" + `;
			container.appendChild(newRow);
			updateBulkCount();
			// Focus on the new key input
			newRow.querySelector('.bulk-key').focus();
		}

		function removeBulkPair(button) {
			const rows = document.querySelectorAll('.bulk-pair-row');
			if (rows.length > 1) {
				button.closest('.bulk-pair-row').remove();
				updateBulkCount();
			}
		}

		function updateBulkCount() {
			const count = document.querySelectorAll('.bulk-pair-row').length;
			document.getElementById('bulkCount').textContent = count;
		}

		async function saveBulkInsert() {
			const rows = document.querySelectorAll('.bulk-pair-row');
			const pairs = [];
			
			for (const row of rows) {
				const key = row.querySelector('.bulk-key').value.trim();
				const value = row.querySelector('.bulk-value').value;
				
				if (key) { // Only add non-empty keys
					pairs.push({ key, value });
				}
			}

			if (pairs.length === 0) {
				showToast('Please add at least one key-value pair', 'error');
				return;
			}

		let successCount = 0;
		let errorCount = 0;

		for (const pair of pairs) {
			const formData = buildForm({ key: pair.key, value: pair.value });

			try {
				const response = await fetch('/api/add', {
					method: 'POST',
					body: formData
				});

				if (response.ok) {
					successCount++;
				} else {
					errorCount++;
				}
			} catch (error) {
				errorCount++;
			}
		}			closeBulkInsertModal();
			
			if (errorCount > 0) {
				showToast('Inserted ' + successCount + ' records. ' + errorCount + ' errors.', 'warning');
			} else {
				showToast('All ' + successCount + ' inserted successfully!', 'success');
			}
			
			await loadFile();
		}

		// Backup modal functions
		function showBackupModal() {
			if (!currentFileName) {
				showToast('Please select a database first', 'error');
				return;
			}
			const filename = currentFileName.split('/').pop().replace('.skv', '');
			document.getElementById('backupName').value = filename + '_backup.json';
			document.getElementById('backupModal').classList.remove('hidden');
		}

		function closeBackupModal() {
			document.getElementById('backupModal').classList.add('hidden');
		}

		async function createBackup() {
			if (!currentFileName) {
				showToast('Please select a database first', 'error');
				return;
			}

			const backupName = document.getElementById('backupName').value.trim();
			if (!backupName) {
				showToast('Please enter a name for the backup', 'error');
				return;
			}

			if (!backupName.endsWith('.json')) {
				showToast('Filename must end with .json', 'error');
				return;
			}

			try {
				const response = await fetch('/api/backup', {
					method: 'POST',
					headers: { 'Content-Type': 'application/json' },
					body: JSON.stringify(Object.assign({ filename: currentFileName }, encryptionParams()))
				});

				if (!response.ok) {
					throw new Error(await response.text());
				}

				// Download the backup file
				const blob = await response.blob();
				const downloadUrl = window.URL.createObjectURL(blob);
				const a = document.createElement('a');
				a.href = downloadUrl;
				a.download = backupName;
				document.body.appendChild(a);
				a.click();
				document.body.removeChild(a);
				window.URL.revokeObjectURL(downloadUrl);

				closeBackupModal();
				showToast('Backup created and downloaded successfully!', 'success');
			} catch (error) {
				showToast('Error creant backup: ' + error.message, 'error');
			}
		}

		// Restore modal functions
		function showRestoreModal() {
			if (!currentFileName) {
				showToast('Please select a database first', 'error');
				return;
			}
			document.getElementById('restoreFile').value = '';
			document.getElementById('restoreModal').classList.remove('hidden');
		}

		function closeRestoreModal() {
			document.getElementById('restoreModal').classList.add('hidden');
		}

		async function restoreBackup() {
			if (!currentFileName) {
				showToast('Please select a database first', 'error');
				return;
			}

			const fileInput = document.getElementById('restoreFile');
			if (!fileInput.files || fileInput.files.length === 0) {
				showToast('Please select a JSON file', 'error');
				return;
			}

			const file = fileInput.files[0];
			if (!file.name.endsWith('.json')) {
				showToast('Please select a valid JSON file', 'error');
				return;
			}

			if (!confirm('Do you want to restore the database from this backup? Existing keys with the same name will be overwritten.')) {
				return;
			}

			try {
				const formData = buildForm({ backup_file: file });

				const response = await fetch('/api/restore', {
					method: 'POST',
					body: formData
				});

				if (!response.ok) {
					throw new Error(await response.text());
				}

				const result = await response.text();
				closeRestoreModal();
				showToast(result, 'success');
				await loadFile();
			} catch (error) {
				showToast('Error restaurant backup: ' + error.message, 'error');
			}
		}

		// Recover modal functions
		function showRecoverModal() {
			if (!currentFileName) {
				showToast('Please select a database first', 'error');
				return;
			}
			// Obtenir el directori i nom del fitxer original
			const nameStart = currentFileName.lastIndexOf('/') + 1;
			const filename = currentFileName.slice(nameStart).replace(/\.skv$/, '');
			// Crear la ruta completa al mateix directori
			const recoveredPath = currentFileName.slice(0, nameStart) + filename + '_recuperada.skv';
			document.getElementById('recoverName').value = recoveredPath;
			document.getElementById('recoverModal').classList.remove('hidden');
		}

		function closeRecoverModal() {
			document.getElementById('recoverModal').classList.add('hidden');
		}

		async function recoverDatabase() {
			if (!currentFileName) {
				showToast('Please select a database first', 'error');
				return;
			}

			const recoverName = document.getElementById('recoverName').value.trim();
			if (!recoverName) {
				showToast('Please enter a name for the recovered database', 'error');
				return;
			}

			if (!recoverName.endsWith('.skv')) {
				showToast('Filename must end with .skv', 'error');
				return;
			}

			if (!confirm('Do you want to recover valid records from the current database? This will create a new database with recoverable records.')) {
				return;
			}

			try {
				const response = await fetch('/api/recover', {
					method: 'POST',
					headers: { 'Content-Type': 'application/json' },
					body: JSON.stringify({ 
						corrupted_file: currentFileName,
						recovered_file: recoverName
					})
				});

				if (!response.ok) {
					throw new Error(await response.text());
				}

				const result = await response.json();
				closeRecoverModal();
				
				showToast('Recovery completed: ' + result.recovered_count + ' records recovered\n' + recoverName, 'success');
				await refreshFileList();
			} catch (error) {
				showToast('Error recuperant: ' + error.message, 'error');
			}
		}

		// Compact database function
		async function compactDatabase() {
			if (!currentFileName) {
				showToast('Please select a database first', 'error');
				return;
			}

			if (!confirm('Do you want to compact the database? This will remove wasted space from deleted records.')) {
				return;
			}

			try {
				const formData = buildForm({});

				const response = await fetch('/api/compact', {
					method: 'POST',
					body: formData
				});

				if (!response.ok) {
					throw new Error(await response.text());
				}

				showToast('Database compacted successfully!', 'success');
				await loadFile();
			} catch (error) {
				showToast('Error compacting: ' + error.message, 'error');
			}
		}

		function formatBytes(bytes) {
			if (bytes < 1024) return bytes + ' B';
			const k = 1024;
			const sizes = ['B', 'KB', 'MB', 'GB'];
			const i = Math.floor(Math.log(bytes) / Math.log(k));
			return (bytes / Math.pow(k, i)).toFixed(2) + ' ' + sizes[i];
		}

		function escapeHtml(text) {
			const entities = { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' };
			return String(text).replace(/[&<>"']/g, c => entities[c]);
		}
	</script>
</body>
</html>
`
	return c.HTML(http.StatusOK, htmlContent)
}

// Llistar fitxers disponibles
func listFilesHandler(c echo.Context) error {
	relPath := c.QueryParam("path")

	// Base directory
	baseDir := "."
	if relPath != "" {
		baseDir = relPath
	}

	files, err := os.ReadDir(baseDir)
	if err != nil {
		return c.String(http.StatusInternalServerError, "Error reading directory: "+err.Error())
	}

	type FileInfo struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	}

	type DirInfo struct {
		Name string `json:"name"`
	}

	fileList := []FileInfo{}
	folderList := []DirInfo{}

	for _, entry := range files {
		// Skip hidden files for root directories only
		if baseDir == "." && strings.HasPrefix(entry.Name(), ".") {
			continue
		}

		if entry.IsDir() {
			folderList = append(folderList, DirInfo{Name: entry.Name()})
		} else if strings.HasSuffix(entry.Name(), ".skv") {
			info, err := entry.Info()
			if err == nil {
				fileList = append(fileList, FileInfo{
					Name: entry.Name(),
					Size: info.Size(),
				})
			}
		}
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"files":   fileList,
		"folders": folderList,
	})
}

// Delete fitxer
func deleteFileHandler(c echo.Context) error {
	path, err := resolvePath(c.QueryParam("file"))
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}

	conn := dbPool.lock(path)
	defer conn.mu.Unlock()
	if err := conn.close(); err != nil {
		log.Printf("Error closing %s: %v", path, err)
	}

	if err := os.Remove(path); err != nil {
		return sendError(c, "Error deleting file", err)
	}
	// El WAL pot quedar si la base de dades estava danyada
	if err := os.Remove(path + ".wal"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return sendError(c, "Error deleting WAL file", err)
	}

	return c.String(http.StatusOK, "File deleted successfully")
}

// Upload handler - guardar fitxer
func uploadFileHandler(c echo.Context) error {
	file, err := c.FormFile("file")
	if err != nil {
		return c.String(http.StatusBadRequest, "Error rebent l'arxiu: "+err.Error())
	}

	path, err := resolvePath(file.Filename)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}

	src, err := file.Open()
	if err != nil {
		return c.String(http.StatusInternalServerError, "Error opening l'arxiu: "+err.Error())
	}
	defer src.Close()

	conn := dbPool.lock(path)
	defer conn.mu.Unlock()

	// No sobreescriure mai una base de dades existent, que podria estar oberta
	dstFile, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if errors.Is(err, fs.ErrExist) {
		return c.String(http.StatusConflict, "Database already exists")
	}
	if err != nil {
		return sendError(c, "Error creating file", err)
	}

	_, err = io.Copy(dstFile, src)
	if closeErr := dstFile.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(path)
		return c.String(http.StatusInternalServerError, "Error copying l'arxiu: "+err.Error())
	}

	return c.String(http.StatusOK, "File uploaded successfully")
}

// corruptedStats retorna les estadístiques d'una base de dades que no es pot llegir
func corruptedStats(path string, cause error) (map[string]interface{}, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"total_records":     0,
		"active_records":    0,
		"deleted_records":   0,
		"file_size":         info.Size(),
		"efficiency":        0.0,
		"wasted_percent":    0.0,
		"average_key_size":  0.0,
		"average_data_size": 0.0,
		"corrupted":         true,
		"error":             cause.Error(),
	}, nil
}

func parseFileHandler(c echo.Context) error {
	path, err := resolvePath(c.FormValue("file"))
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}

	// Obtenir paràmetres de xifrat
	opts, err := getEncryptionOptions(c)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}

	// Definir tipus Record
	type Record struct {
		Key       string `json:"key"`
		KeyHex    string `json:"key_hex"` // Clau exacta, encara que no sigui UTF-8
		Value     string `json:"value"`
		IsText    bool   `json:"is_text"`
		HexValue  string `json:"hex_value"`
		ValueSize int    `json:"value_size"`
	}

	var statsMap map[string]interface{}
	records := []Record{}

	// Utilitzar withDB per gestionar la connexió de forma segura
	err = withDB(path, opts, func(db *skv.SKV) error {
		// Obtenir estadístiques
		stats, err := db.Verify()
		if err != nil {
			return err
		}

		// Utilitzar cursor per obtenir registres ordenats per clau
		corruptedKeys := []string{}

		cursor := db.NewCursor(nil) // nil per obtenir tots els registres ordenats
		defer cursor.Close()

		for {
			key, value, err := cursor.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				// Skip corrupted records and track them
				if key, keyErr := cursor.Key(); keyErr == nil {
					corruptedKeys = append(corruptedKeys, string(key))
				}
				continue
			}
			records = append(records, Record{
				Key:       string(key),
				KeyHex:    hex.EncodeToString(key),
				Value:     string(value),
				IsText:    isPrintable(value),
				HexValue:  hex.EncodeToString(value),
				ValueSize: len(value),
			})
		}

		// Add warning if there are corrupted records
		statsMap = map[string]interface{}{
			"total_records":     stats.TotalRecords,
			"active_records":    stats.ActiveRecords,
			"deleted_records":   stats.DeletedRecords,
			"file_size":         stats.FileSize,
			"efficiency":        stats.Efficiency,
			"wasted_percent":    stats.WastedPercent,
			"average_key_size":  stats.AverageKeySize,
			"average_data_size": stats.AverageDataSize,
		}

		if len(corruptedKeys) > 0 {
			statsMap["corrupted_keys"] = corruptedKeys
			statsMap["corrupted_count"] = len(corruptedKeys)
		}

		return nil
	})

	if err != nil {
		// Una contrasenya incorrecta o un fitxer bloquejat no són una corrupció
		if isAccessError(err) {
			return sendError(c, "Error opening SKV file", err)
		}
		records = []Record{}
		if statsMap, err = corruptedStats(path, err); err != nil {
			return sendError(c, "Error opening SKV file", err)
		}
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"stats":   statsMap,
		"records": records,
	})
}

// recordRequest conté els paràmetres comuns de les operacions amb un registre
type recordRequest struct {
	path string
	key  []byte
	opts *skv.Options
}

func getRecordRequest(c echo.Context) (*recordRequest, error) {
	path, err := resolvePath(c.FormValue("filename"))
	if err != nil {
		return nil, err
	}

	// key_hex permet indicar claus que no són UTF-8 o que tenen salts de línia,
	// que els formularis modifiquen
	key := []byte(c.FormValue("key"))
	if keyHex := c.FormValue("key_hex"); keyHex != "" {
		if key, err = decodeHex(keyHex); err != nil {
			return nil, fmt.Errorf("Invalid hex key: %w", err)
		}
	}
	if len(key) == 0 {
		return nil, errors.New("Key cannot be empty")
	}

	opts, err := getEncryptionOptions(c)
	if err != nil {
		return nil, err
	}
	return &recordRequest{path: path, key: key, opts: opts}, nil
}

func getRecordValue(c echo.Context) ([]byte, error) {
	value := c.FormValue("value")
	if c.FormValue("is_hex") != "true" {
		return []byte(value), nil
	}
	data, err := decodeHex(value)
	if err != nil {
		return nil, fmt.Errorf("Invalid hex value: %w", err)
	}
	return data, nil
}

// decodeHex descodifica un text hexadecimal, ignorant els espais i salts de línia
func decodeHex(text string) ([]byte, error) {
	return hex.DecodeString(strings.Join(strings.Fields(text), ""))
}

// API per actualitzar un registre
func updateRecordHandler(c echo.Context) error {
	req, err := getRecordRequest(c)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}
	value, err := getRecordValue(c)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}

	err = withDB(req.path, req.opts, func(db *skv.SKV) error {
		return db.Update(req.key, value)
	})
	if err != nil {
		return sendError(c, "Error updating record", err)
	}

	return c.String(http.StatusOK, "Record updated successfully")
}

// Crear nova base de dades
func createDbHandler(c echo.Context) error {
	var req struct {
		Name       string `json:"name"`
		Encryption string `json:"encryption"`
		Password   string `json:"password"`
	}

	if err := c.Bind(&req); err != nil {
		return c.String(http.StatusBadRequest, "Invalid request")
	}

	path, err := resolvePath(req.Name)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}
	opts, err := encryptionOptions(req.Encryption, req.Password)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}

	// Crear directori si no existeix
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return sendError(c, "Cannot create directory", err)
	}

	conn := dbPool.lock(path)
	defer conn.mu.Unlock()

	// Comprovar si ja existeix
	if _, err := os.Stat(path); err == nil {
		return c.String(http.StatusConflict, "Database already exists")
	}
	// Podria estar oberta si el fitxer s'ha esborrat des de fora
	conn.close()

	// Crear base de dades buida - SKV crea el fitxer automàticament
	db, err := skv.OpenWithOptions(path, opts)
	if err != nil {
		return sendError(c, "Cannot create database", err)
	}

	if err := db.Close(); err != nil {
		return c.String(http.StatusInternalServerError, "Cannot close database: "+err.Error())
	}

	return c.String(http.StatusOK, "Database created successfully")
}

// getEncryptionOptions crea les opcions de SKV amb els paràmetres de xifrat del
// formulari o de la URL
func getEncryptionOptions(c echo.Context) (*skv.Options, error) {
	return encryptionOptions(c.FormValue("encryption"), c.FormValue("password"))
}

func encryptionOptions(encryption, password string) (*skv.Options, error) {
	opts := skv.DefaultOptions()

	switch encryption {
	case "", "none":
		return opts, nil
	case "aes":
		opts.Encryption = skv.EncryptionAES
	case "simplecipher":
		opts.Encryption = skv.EncryptionSimpleCipher
	default:
		return nil, errors.New("invalid encryption type")
	}

	if password == "" {
		return nil, errors.New("password is required for encryption")
	}
	opts.EncryptionPassword = password
	return opts, nil
}

// Afegir nou registre
func addRecordHandler(c echo.Context) error {
	req, err := getRecordRequest(c)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}
	value, err := getRecordValue(c)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}

	err = withDB(req.path, req.opts, func(db *skv.SKV) error {
		return db.Put(req.key, value)
	})
	if err != nil {
		return sendError(c, "Cannot add record", err)
	}

	return c.String(http.StatusOK, "Record added successfully")
}

// Delete registre
func deleteRecordHandler(c echo.Context) error {
	req, err := getRecordRequest(c)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}

	err = withDB(req.path, req.opts, func(db *skv.SKV) error {
		return db.Delete(req.key)
	})
	if err != nil {
		return sendError(c, "Cannot delete record", err)
	}

	return c.String(http.StatusOK, "Record deleted successfully")
}

// Compact database handler
func compactDbHandler(c echo.Context) error {
	path, err := resolvePath(c.FormValue("filename"))
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}

	opts, err := getEncryptionOptions(c)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}

	err = withDB(path, opts, func(db *skv.SKV) error {
		return db.Compact()
	})

	if err != nil {
		return sendError(c, "Cannot compact database", err)
	}

	return c.String(http.StatusOK, "Database compacted successfully")
}

// Recover handler
func recoverDbHandler(c echo.Context) error {
	var req struct {
		CorruptedFile string `json:"corrupted_file"`
		RecoveredFile string `json:"recovered_file"`
	}

	if err := c.Bind(&req); err != nil {
		return c.String(http.StatusBadRequest, "Invalid request")
	}

	damaged, err := resolvePath(req.CorruptedFile)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}
	recovered, err := resolvePath(req.RecoveredFile)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}

	// Comprovar que el fitxer corrupte existeix
	info, err := os.Stat(damaged)
	if err != nil {
		return sendError(c, "Cannot read corrupted file", err)
	}

	// Comprovar que el fitxer recuperat no existeix
	if _, err := os.Stat(recovered); err == nil {
		return c.String(http.StatusConflict, "Recovered file already exists")
	}

	// Crear directori de destinació si no existeix
	if err := os.MkdirAll(filepath.Dir(recovered), 0755); err != nil {
		return sendError(c, "Cannot create directory", err)
	}

	// Evitar que el fitxer es modifiqui mentre es llegeix
	conn := dbPool.lock(damaged)
	defer conn.mu.Unlock()

	stats, err := skv.RecoverFile(damaged, recovered)
	if err != nil {
		return sendError(c, "Cannot recover database", err)
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"recovered_count": stats.Records,
		"total_scanned":   info.Size(),
	})
}

// Backup handler
func backupHandler(c echo.Context) error {
	var req struct {
		Filename   string `json:"filename"`
		Encryption string `json:"encryption"`
		Password   string `json:"password"`
	}

	if err := c.Bind(&req); err != nil {
		return c.String(http.StatusBadRequest, "Invalid request")
	}

	path, err := resolvePath(req.Filename)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}
	opts, err := encryptionOptions(req.Encryption, req.Password)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}

	// Create temporary file for backup
	tmpDir, err := os.MkdirTemp("", "eskv-backup-")
	if err != nil {
		return c.String(http.StatusInternalServerError, "Cannot create temporary directory: "+err.Error())
	}
	defer os.RemoveAll(tmpDir)
	tmpFile := filepath.Join(tmpDir, "backup.json")

	// Fer servir el pool: SKV no permet obrir la mateixa BD dues vegades
	err = withDB(path, opts, func(db *skv.SKV) error {
		return db.Backup(tmpFile)
	})
	if err != nil {
		return sendError(c, "Cannot create backup", err)
	}

	// Send file to client
	return c.File(tmpFile)
}

// Restore handler
func restoreHandler(c echo.Context) error {
	path, err := resolvePath(c.FormValue("filename"))
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}

	opts, err := getEncryptionOptions(c)
	if err != nil {
		return c.String(http.StatusBadRequest, err.Error())
	}

	// Get uploaded file
	file, err := c.FormFile("backup_file")
	if err != nil {
		return c.String(http.StatusBadRequest, "Backup file is required")
	}

	// Save uploaded file temporarily
	src, err := file.Open()
	if err != nil {
		return c.String(http.StatusInternalServerError, "Error opening uploaded file: "+err.Error())
	}
	defer src.Close()

	dst, err := os.CreateTemp("", "eskv-restore-*.json")
	if err != nil {
		return c.String(http.StatusInternalServerError, "Error creating temporary file: "+err.Error())
	}
	tmpFile := dst.Name()
	defer os.Remove(tmpFile)

	_, err = io.Copy(dst, src)
	if closeErr := dst.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return c.String(http.StatusInternalServerError, "Error saving file: "+err.Error())
	}

	count := 0
	err = withDB(path, opts, func(db *skv.SKV) error {
		if err := db.Restore(tmpFile); err != nil {
			return err
		}
		count = db.Count()
		return nil
	})
	if err != nil {
		return sendError(c, "Cannot restore backup", err)
	}
	return c.String(http.StatusOK, fmt.Sprintf("Backup restaurat correctament! (%d claus)", count))
}

// Funcions auxiliars

// isPrintable indica si les dades es poden mostrar i editar com a text
func isPrintable(data []byte) bool {
	if !utf8.Valid(data) {
		return false
	}
	for _, r := range string(data) {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return false
		}
	}
	return true
}

func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

// Heartbeat handler: una pàgina continua oberta
func heartbeatHandler(c echo.Context) error {
	clients.alive(c.QueryParam("id"), time.Now())
	return c.NoContent(http.StatusOK)
}

// Bye handler: s'ha tancat una pàgina
func byeHandler(c echo.Context) error {
	clients.closed(c.QueryParam("id"), time.Now())
	return c.NoContent(http.StatusOK)
}

// localHostOnly rebutja les peticions dirigides a un altre nom de host, que una
// web maliciosa podria fer apuntar a aquesta màquina (DNS rebinding)
func localHostOnly(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		host := c.Request().Host
		if name, _, err := net.SplitHostPort(host); err == nil {
			host = name
		}
		ip := net.ParseIP(strings.Trim(host, "[]"))
		if host != "localhost" && !ip.IsLoopback() {
			return c.String(http.StatusForbidden, "Forbidden host")
		}
		return next(c)
	}
}

func newServer() *echo.Echo {
	e := echo.New()
	e.HideBanner = true

	// Middleware
	e.Use(middleware.LoggerWithConfig(middleware.LoggerConfig{
		// Sense els paràmetres de la URL, que poden contenir la contrasenya
		Format: "${time_rfc3339} ${status} ${method} ${path} ${latency_human} ${error}\n",
		Skipper: func(c echo.Context) bool {
			return c.Path() == "/api/heartbeat"
		},
	}))
	e.Use(middleware.Recover())
	e.Use(localHostOnly)
	// Altres webs obertes al navegador no poden modificar les bases de dades
	e.Use(echo.WrapMiddleware(http.NewCrossOriginProtection().Handler))

	// Rutes
	e.GET("/", indexHandler)
	e.GET("/api/files", listFilesHandler)
	e.DELETE("/api/files", deleteFileHandler)
	e.POST("/api/upload", uploadFileHandler)
	e.GET("/api/parse", parseFileHandler)
	e.POST("/api/parse", parseFileHandler)
	e.POST("/api/create", createDbHandler)
	e.POST("/api/add", addRecordHandler)
	e.POST("/api/update", updateRecordHandler)
	e.POST("/api/delete", deleteRecordHandler)
	e.POST("/api/compact", compactDbHandler)
	e.POST("/api/recover", recoverDbHandler)
	e.POST("/api/backup", backupHandler)
	e.POST("/api/restore", restoreHandler)
	e.POST("/api/heartbeat", heartbeatHandler)
	e.POST("/api/bye", byeHandler)
	return e
}

func main() {
	e := newServer()

	// Obrir el port abans que el navegador, per si ja està ocupat
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		log.Fatal("Error del servidor: ", err)
	}
	e.Listener = listener

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)

	serverErr := make(chan error, 1)
	go func() {
		serverErr <- e.Start(listenAddr)
	}()
	fmt.Printf("🚀 Servidor escoltant a %s\n", listenAddr)

	fmt.Printf("Obrint navegador a: %s\n", serverURL)
	if err := openBrowser(serverURL); err != nil {
		log.Printf("Error opening el navegador: %v", err)
	}

	cleanup := time.NewTicker(1 * time.Minute)
	defer cleanup.Stop()
	monitor := time.NewTicker(1 * time.Second)
	defer monitor.Stop()

loop:
	for {
		select {
		case <-quit:
			log.Println("Rebut senyal d'interrupció...")
			break loop
		case err := <-serverErr:
			log.Printf("Error del servidor: %v", err)
			break loop
		case now := <-cleanup.C:
			dbPool.closeIdle(now)
		case now := <-monitor.C:
			if clients.allClosed(now) {
				log.Println("Navegador tancat. Tancant servidor...")
				break loop
			}
		}
	}

	// Primer s'atura el servidor, perquè cap petició trobi la seva BD tancada
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := e.Shutdown(ctx); err != nil {
		log.Printf("Error durant el tancament: %v\n", err)
	}
	log.Println("Tancant connexions de bases de dades...")
	dbPool.closeAll()
	log.Println("Servidor tancat correctament")
}
