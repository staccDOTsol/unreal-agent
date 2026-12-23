-- Noti Hub for Hammerspoon. No listener, configuration import or service startup.
local M = { name = "NotiHub" }
M.version = "1.0.0"

local directory = debug.getinfo(1, "S").source:match("^@(.*/)")
local storage = "NotiHub.desktop.v1"
local limit, mergeSeconds = 80, 90
local rows, serial, zoom = {}, 0, 1
local active, ready, retain, checking = false, false, false, false
local generation, lastProbe = 0, nil
local menu, timer, deadline, web, controller
local cards = {}

local function unread()
    local n = 0
    for _, row in ipairs(rows) do if not row.read then n = n + 1 end end
    return n
end

local function validString(s, max)
    return type(s) == "string" and #s <= max and utf8.len(s) ~= nil
end

local function validRow(r)
    return type(r) == "table" and math.type(r.id) == "integer" and r.id > 0
        and validString(r.title, 512) and validString(r.source, 128)
        and validString(r.body, 4096) and math.type(r.ts) == "integer"
        and r.ts > 0 and r.ts <= os.time() + 5 and type(r.read) == "boolean"
        and math.type(r.count) == "integer" and r.count > 0
        and (r.level == "info" or r.level == "warn" or r.level == "critical")
end

local function save()
    if retain then hs.settings.set(storage, {rows = rows, serial = serial, zoom = zoom}) end
end

local function restore()
    if not retain then return end
    local data = hs.settings.get(storage)
    if type(data) ~= "table" or type(data.rows) ~= "table" then return end
    if type(data.zoom) == "number" then zoom = math.max(0.6, math.min(data.zoom, 2)) end
    if math.type(data.serial) == "integer" then serial = math.max(serial, data.serial) end
    local seen = {}
    for _, r in ipairs(data.rows) do
        if validRow(r) and not seen[r.id] and #rows < limit then
            rows[#rows + 1], seen[r.id] = r, true
            serial = math.max(serial, r.id)
        end
    end
end

function M:status()
    return { version = self.version, active = active, visible = ready and web ~= nil and web:isVisible(),
        unread = unread(), count = #rows, zoom = zoom, gateway = lastProbe or "Unknown",
        checking = checking, persistent = retain }
end

local function present()
    local n = unread()
    if menu then menu:setTitle("Hub " .. n) end
    if not ready or not web then return end
    local state = M:status()
    state.cards, state.items = cards, rows
    state.updated = os.date("%H:%M:%S")
    web:evaluateJavaScript("window.render(" .. hs.json.encode(state) .. ")")
end

local function changed()
    save()
    present()
end

function M:push(event)
    assert(active, "Start Noti Hub first")
    assert(type(event) == "table", "Expected an event table")
    local source, title = event.source or "Local", event.title
    local body, level = event.body or "", event.level or "info"
    local now = os.time()
    local row = {id = serial + 1, title = title, source = source, level = level,
        body = body, ts = now, count = 1, read = false}
    assert(validRow(row) and title:find("%S") and source:find("%S"), "Invalid notification")
    for i, r in ipairs(rows) do
        if r.title == title and r.source == source and now >= r.ts and now - r.ts <= mergeSeconds then
            row.id, row.count = r.id, r.count + 1
            table.remove(rows, i)
            break
        end
    end
    serial = math.max(serial, row.id)
    table.insert(rows, 1, row)
    if #rows > limit then table.remove(rows) end
    changed()
    return row.id, row.count
end

function M:dismiss(id)
    for i, row in ipairs(rows) do
        if row.id == id then table.remove(rows, i); changed(); return true end
    end
    return false
end

function M:markRead()
    for _, row in ipairs(rows) do row.read = true end
    changed()
end

local function localCards()
    local disk = hs.fs.volume.allVolumes()["/"] or {}
    local free = disk.NSURLVolumeAvailableCapacityKey
    local battery = hs.battery.percentage()
    local hasBattery = battery and battery >= 0 and battery <= 100
    return {
        {label = "Divebar", value = lastProbe or "Checking", warn = lastProbe == "Offline"},
        {label = "Free space", value = free and string.format("%.1f GiB", free / 1073741824) or "Unknown"},
        {label = hasBattery and "Battery" or "Thermal",
            value = hasBattery and string.format("%.0f%%", battery) or hs.host.thermalState() or "Unknown",
            warn = hasBattery and battery < 20 or false}
    }
end

-- Only the gateway's documented, read-only loopback health method is used.
-- No redirects, no inference and no saved provider, route or model fields.
function M:refresh()
    if not active or checking then return end
    generation = generation + 1
    local request = generation
    checking, cards = true, localCards()
    present()
    local function finish(online)
        if request ~= generation or not checking or not active then return end
        checking = false
        if deadline then deadline:stop(); deadline = nil end
        local previous = lastProbe
        lastProbe = online and "Online" or "Offline"
        cards[1].value, cards[1].warn = lastProbe, not online
        if previous and previous ~= lastProbe then
            M:push({source = "Divebar", title = "Gateway " .. lastProbe:lower(),
                    level = online and "info" or "warn"})
        else
            present()
        end
    end
    deadline = hs.timer.doAfter(4, function() finish(false) end)
    hs.http.doAsyncRequest("http://127.0.0.1:8484/health", "GET", nil,
        {["Cache-Control"] = "no-cache, no-store"}, function(code, body)
            if code ~= 200 or type(body) ~= "string" or #body > 65536 then finish(false); return end
            local ok, data = pcall(hs.json.decode, body)
            finish(ok and type(data) == "table" and data.object == "gateway.health" and data.status == "ok")
        end, false)
end

local function action(msg)
    local value = tostring(msg.body or "")
    if value == "ready" then ready = true; present()
    elseif value == "refresh" then M:refresh()
    elseif value == "read" then M:markRead()
    elseif value:match("^dismiss:%d+$") then M:dismiss(tonumber(value:sub(9)))
    elseif value:match("^zoom:%d%.%d$") then
        zoom = math.min(2, math.max(0.6, tonumber(value:sub(6))))
        save()
    end
end

function M:show()
    assert(active, "Start Noti Hub first")
    if web then web:show(); present(); return self end
    local path = (self.spoonPath or directory) .. "hud.html"
    local file = assert(io.open(path, "r"))
    local html = file:read("*a")
    file:close()
    local screen = hs.screen.mainScreen():frame()
    local width = math.min(screen.w, 420)
    local height = math.min(screen.h - 24, 530)
    controller = hs.webview.usercontent.new("notiDesktop")
    controller:setCallback(function(msg) if active then action(msg) end end)
    local window = hs.webview.new({x = screen.x + screen.w - width - 16,
        y = screen.y + 12, w = width, h = height}, {}, controller)
    web, self.window = window, window
    window:windowStyle({"titled", "closable", "resizable", "utility", "miniaturizable"})
    window:windowTitle("Noti Hub " .. self.version)
    window:behaviorAsLabels({"canJoinAllSpaces", "fullScreenAuxiliary"})
    window:level(hs.drawing.windowLevels.floating)
    window:allowTextEntry(true)
    window:windowCallback(function(event)
        if event == "closing" and window == web then
            web, self.window, controller, ready = nil, nil, nil, false
        end
    end)
    window:html(html)
    window:show()
    return self
end

function M:start(options)
    if active then return self:show() end
    retain = options ~= nil and options.retain == true
    active, lastProbe, rows, zoom, serial = true, nil, {}, 1, 0
    restore()
    menu = hs.menubar.new()
    if menu then
        menu:setMenu(function()
            return {
                { title = "Noti Hub " .. self.version, disabled = true },
                { title = (web and web:isVisible()) and "Hide" or "Show",
                  fn = function() if web and web:isVisible() then web:hide() else self:show() end end },
                { title = "Mark all read", disabled = unread() == 0, fn = function() self:markRead() end },
                { title = "Stop Noti Hub", fn = function() self:stop() end }
            }
        end)
    end
    self:refresh()
    timer = hs.timer.doEvery(30, function() self:refresh() end)
    return self:show()
end

function M:stop()
    if not active then return self end
    generation, active, checking, ready = generation + 1, false, false, false
    if timer then timer:stop(); timer = nil end
    if deadline then deadline:stop(); deadline = nil end
    if menu then menu:delete(); menu = nil end
    local old = web
    web, self.window, controller = nil, nil, nil
    if old then old:delete() end
    rows, cards, lastProbe, retain = {}, {}, nil, false
    return self
end

return M
