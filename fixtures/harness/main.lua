-- Deterministic test harness for channel E2E: each turn reads the inbox with the real
-- bcc and answers every "e2e-<12 hex> <action>" command it finds, again through bcc.
--
-- Actions: reply (reply to the command), long (a body several Rich Messages long),
-- attach (send attachment.txt from the workspace), dm (write to the sender directly),
-- quote (repeat the quoted message), edited (confirm an edit whose history holds the
-- "<marker> draft" original) and echo (send back the attachment at "path:<path>").
local bcn = require "bcn"
local process = require "bcn.process"

local byte, find, sub, concat = string.byte, string.find, string.sub, table.concat

local NL, CR, SPACE, AT, LBRACKET, LPAREN = 10, 13, 32, 64, 91, 40
local COMMA, RPAREN, RBRACKET = 44, 41, 93
local SECTIONS = 80
local IS_WINDOWS = bcn.dirsep == "\\"

local sessions = {}
local root_post_marker = ""

local function is_hex(b)
	return b ~= nil and ((b >= 48 and b <= 57) or (b >= 97 and b <= 102))
end

local function is_letter(b)
	return b ~= nil and ((b >= 65 and b <= 90) or (b >= 97 and b <= 122))
end

local function is_digit(b)
	return b ~= nil and b >= 48 and b <= 57
end

-- content_end is the index of a line's last byte before its line ending.
local function content_end(line)
	local n = #line
	local b = byte(line, n)
	while n > 0 and (b == NL or b == CR) do
		n = n - 1
		b = byte(line, n)
	end
	return n
end

-- starts reports whether s holds w at pos, without copying either.
local function starts(s, pos, w)
	return find(s, w, pos, true) == pos
end

-- word reports whether s holds the whole word w at pos.
local function word(s, pos, w)
	return starts(s, pos, w) and not is_letter(byte(s, pos + #w))
end

-- field is the value of " key=value" inside line[from..limit], or nil.
local function field(line, key, from, limit)
	local at = find(line, key, from, true)
	if at == nil or at > limit then
		return nil
	end
	local first = at + #key
	local stop = find(line, " ", first, true)
	if stop == nil or stop > limit then
		stop = limit
	end
	return sub(line, first, stop - 1)
end

-- sender fills entry.handle and entry.body from "@handle(Name): body" or
-- "@handle: body" at line[from..n].
local function sender(entry, line, from, n)
	if byte(line, from) == AT then
		local colon = find(line, ": ", from, true)
		if colon ~= nil and colon <= n then
			local stop = colon
			local paren = find(line, "(", from, true)
			if paren ~= nil and paren < colon then
				stop = paren
			end
			entry.handle = sub(line, from + 1, stop - 1)
			entry.body = sub(line, colon + 2, n)
			return entry
		end
	end
	entry.handle = ""
	entry.body = sub(line, from, n)
	return entry
end

-- header parses "[target=T msg=ID ...] @handle(Name): body".
local function header(line, n)
	local msg_at = find(line, " msg=", 9, true)
	local close = msg_at and find(line, "] ", msg_at, true)
	if close == nil or close > n then
		return nil
	end
	local id_end = find(line, " ", msg_at + 5, true)
	if id_end == nil or id_end > close then
		id_end = close
	end
	return sender({
		target = sub(line, 9, msg_at - 1),
		id = sub(line, msg_at + 5, id_end - 1),
		reply_to = field(line, " reply_to=", id_end, close),
		edit_of = field(line, " edit_of=", id_end, close),
	}, line, close + 2, n)
end

-- reference parses "[1/2 seq=3 msg=ID ...] @handle: body", a quoted or history line.
local function reference(line, n)
	if byte(line, 1) ~= LBRACKET or not is_digit(byte(line, 2)) then
		return nil
	end
	local msg_at = find(line, " msg=", 2, true)
	local close = msg_at and find(line, "] ", msg_at, true)
	if close == nil or close > n then
		return nil
	end
	local id_end = find(line, " ", msg_at + 5, true)
	if id_end == nil or id_end > close then
		id_end = close
	end
	return sender({ id = sub(line, msg_at + 5, id_end - 1) }, line, close + 2, n)
end

-- without_attachments drops the " [N attachments: ...]" suffix bcc appends.
local function without_attachments(body)
	local cut
	local at = find(body, " [", 1, true)
	while at ~= nil do
		local pos = at + 2
		if is_digit(byte(body, pos)) then
			while is_digit(byte(body, pos)) do
				pos = pos + 1
			end
			if starts(body, pos, " attachment") then
				cut = at
			end
		end
		at = find(body, " [", at + 2, true)
	end
	if cut == nil then
		return body
	end
	return sub(body, 1, cut - 1)
end

-- marker finds "e2e-<12 hex> " in body: the marker and where its action starts.
local function marker(body)
	local at = find(body, "e2e-", 1, true)
	while at ~= nil do
		local ok = true
		for i = at + 4, at + 15 do
			if not is_hex(byte(body, i)) then
				ok = false
				break
			end
		end
		if ok and byte(body, at + 16) == SPACE and is_letter(byte(body, at + 17)) then
			return sub(body, at, at + 15), at + 17
		end
		at = find(body, "e2e-", at + 4, true)
	end
end

-- bcc runs the real bcc from the session's PATH (workspace/.bcn/bin) and returns its stdout lines.
local function bcc(session, args, input)
	local command, argv
	if IS_WINDOWS then
		command = "cmd"
		argv = { "/c", "bcc" }
		for i = 1, #args do
			argv[i + 2] = args[i]
		end
	else
		command = "env"
		argv = { "bcc" }
		for i = 1, #args do
			argv[i + 1] = args[i]
		end
	end
	local p = process.spawn { command = command, args = argv, env = session.environment }
	if input ~= nil then
		p:write(input)
		p:close_stdin()
	end
	local lines, n = {}, 0
	local line = p:read_line()
	while line ~= nil do
		n = n + 1
		lines[n] = line
		line = p:read_line()
	end
	local errors = {}
	line = p:read_error_line()
	while line ~= nil do
		errors[#errors + 1] = line
		line = p:read_error_line()
	end
	local code = p:wait()
	if code ~= 0 then
		bcn.error("BCC_FAILED", "bcc " .. args[1] .. " " .. (args[2] or "") .. " exited " .. code .. ": " .. concat(errors))
	end
	return lines, n
end

local function contains(lines, n, text)
	for i = 1, n do
		if find(lines[i], text, 1, true) ~= nil then
			return true
		end
	end
	return false
end

local function send(session, target, body, flag, value)
	local args = { "message", "send", "--target", target }
	if flag ~= nil then
		args[5], args[6] = flag, value
	end
	local lines, n = bcc(session, args, body)
	if contains(lines, n, "saved as a draft") then
		bcc(session, { "message", "send", "--send-draft", "--target", target })
	end
end

local function long_body(mark)
	local parts = { "# " .. mark .. " long" }
	for number = 1, SECTIONS do
		local lines = { string.format("## %s-%04d\n", mark, number) }
		for item = 1, 6 do
			lines[item + 1] = string.format(
				"- item %d of section %d belongs to a checklist that needs more than one Rich Message", item, number)
		end
		parts[#parts + 1] = concat(lines, "\n")
		if number == SECTIONS // 2 then
			local fenced = { "```text" }
			for i = 1, 20 do
				fenced[i + 1] = string.format("%s fenced %d", mark, i)
			end
			fenced[#fenced + 1] = "```"
			parts[#parts + 1] = concat(fenced, "\n")
		end
	end
	parts[#parts + 1] = string.format("END %s %d", mark, SECTIONS)
	return concat(parts, "\n\n")
end

-- attachment_path is the value of "path:<path>" in body, up to , ) or ].
local function attachment_path(body)
	local at = find(body, "path:", 1, true)
	if at == nil then
		return nil
	end
	local first, stop = at + 5, at + 5
	local b = byte(body, stop)
	while b ~= nil and b ~= COMMA and b ~= RPAREN and b ~= RBRACKET and b ~= NL do
		stop = stop + 1
		b = byte(body, stop)
	end
	if stop == first then
		return nil
	end
	return sub(body, first, stop - 1)
end

local function quoted_text(session, msg, quoted)
	local text = msg.reply_to and quoted[msg.reply_to]
	if text ~= nil or msg.reply_to == nil then
		return text
	end
	local lines, n = bcc(session, { "message", "read", "--target", msg.target, "--around", msg.reply_to })
	for i = 1, n do
		local line = lines[i]
		local ref = reference(line, content_end(line))
		if ref ~= nil and ref.id == msg.reply_to then
			return without_attachments(ref.body)
		end
	end
end

local function answer(session, msg, quoted, turn)
	local mark, at = marker(msg.body)
	if mark == nil then
		-- An approved topic root can wake the harness before a bot can be mentioned.
		-- Post threads have " · " in their target label; DMs do not start with "#".
		if root_post_marker ~= "" and starts(msg.target, 1, "#") and find(msg.target, " · ", 1, true) == nil then
			send(session, msg.target, root_post_marker .. " post")
		end
		return
	end
	local body = msg.body
	if word(body, at, "reply") then
		send(session, msg.target, mark .. " reply", "--reply-to", msg.id)
	elseif word(body, at, "long") then
		send(session, msg.target, long_body(mark))
	elseif word(body, at, "attach") then
		send(session, msg.target, "", "--attachment", "attachment.txt")
	elseif word(body, at, "dm") then
		if msg.handle == "" then
			bcn.error("E2E_COMMAND", "dm command without a sender handle")
		end
		send(session, "dm:@" .. msg.handle, mark .. " dm")
	elseif word(body, at, "approval") then
		local result = bcn.call(".agent." .. bcn.instance.agent, "request_approval", {
			request_id = mark, session_id = session.id, turn_id = turn.id,
			action = mark, details = { reason = "Shared channel approval acceptance" },
			created_at_ms = bcn.now(), allowed_scopes = bcn.json.array({ "once" }),
		}, 180000)
		send(session, msg.target, mark .. " " .. result.decision)
	elseif word(body, at, "quote") then
		local text = quoted_text(session, msg, quoted)
		if text == nil then
			bcn.error("E2E_COMMAND", "could not resolve quoted message " .. tostring(msg.reply_to))
		end
		send(session, msg.target, text)
	elseif word(body, at, "edited") then
		if msg.edit_of ~= nil then
			local lines, n = bcc(session, { "message", "read", "--target", msg.target, "--around", msg.edit_of })
			if contains(lines, n, mark .. " draft") then
				send(session, msg.target, mark .. " edited", "--reply-to", msg.id)
			else
				bcn.log.warning("e2e-harness: edit history of %s misses the draft", msg.edit_of)
			end
		end
	elseif word(body, at, "echo") then
		local path = attachment_path(body)
		if path == nil then
			bcn.error("E2E_COMMAND", "echo command arrived without a materialized attachment path")
		end
		send(session, msg.target, "", "--attachment", path)
	end
end

-- inbox reads `bcc message check` into its new messages and the bodies of the
-- messages they quote.
local function inbox(session)
	local lines, n = bcc(session, { "message", "check" })
	local messages, quoted = {}, {}
	local last, last_quote
	for i = 1, n do
		local line = lines[i]
		local stop = content_end(line)
		if stop == 0 or starts(line, 1, "New messages:") or starts(line, 1, "Referenced messages:") then
			last, last_quote = nil, nil
		elseif starts(line, 1, "[target=") then
			last, last_quote = header(line, stop), nil
			if last ~= nil then
				messages[#messages + 1] = last
				quoted[last.id] = without_attachments(last.body)
			end
		else
			local ref = reference(line, stop)
			if ref ~= nil then
				last, last_quote = nil, ref.id
				quoted[ref.id] = without_attachments(ref.body)
			elseif last ~= nil then
				last.body = last.body .. "\n" .. sub(line, 1, stop)
				quoted[last.id] = without_attachments(last.body)
			elseif last_quote ~= nil then
				quoted[last_quote] = quoted[last_quote] .. "\n" .. sub(line, 1, stop)
			end
		end
	end
	return messages, quoted
end

local function event(session, turn, payload)
	return {
		session_id = session.id, turn_id = turn.id, provider = "e2e-harness",
		provider_session_id = session.id, provider_turn_id = turn.id,
		occurred_at_ms = bcn.now(), payload = payload,
	}
end

local function run_turn(session, turn, stream_id)
	local target = ".agent." .. bcn.instance.agent
	bcn.send(target, "turn_event", stream_id, event(session, turn, { type = "started" }))
	local ok, err = pcall(function()
		local messages, quoted = inbox(session)
		for i = 1, #messages do
			answer(session, messages[i], quoted, turn)
		end
	end)
	if ok then
		bcn.send(target, "turn_event", stream_id, event(session, turn, { type = "completed" }))
	else
		local message = type(err) == "table" and err.message or tostring(err)
		bcn.log.error("e2e-harness: turn %s failed: %s", turn.id, message)
		bcn.send(target, "turn_event", stream_id, event(session, turn, {
			type = "failed", failure = { reason = "execution", message = message },
		}))
	end
	bcn.send(target, "turn_event", stream_id, nil)
end

bcn.start {
	start = function(_, options)
		root_post_marker = options.root_post_marker or ""
		return { quota = false }
	end,
	inspect = function()
		return {
			available = true, version = "0.4.0-e2e",
			models = { { id = "e2e-echo", name = "E2E Echo", default = true } },
			skills = {}, mcp_servers = {},
		}
	end,
	start_session = function(request)
		sessions[request.id] = request
		return { status = "confirmed", value = { id = request.id, provider_thread_id = request.id } }
	end,
	reconcile_session = function(session)
		return { status = "confirmed", value = { session = session, has_stream = false } }
	end,
	start_turn = function(session, turn, stream_id)
		local known = sessions[session.id]
		if known == nil then
			return { unavailable = true, message = "e2e-harness: unknown session " .. tostring(session.id) }
		end
		bcn.fork(function()
			run_turn(known, turn, stream_id)
		end)
		return { ok = true }
	end,
	steer_turn = function()
		return false
	end,
	has_background_job = function()
		return false
	end,
	close_turn = function() end,
	read_quota = function()
		return nil
	end,
	stop_session = function(session)
		sessions[session.id] = nil
		return { status = "confirmed", value = session }
	end,
}
