-- Loopback test channel for the shared acceptance runner. The runner's HTTP server
-- stands in for the chat platform: this instance long-polls it for inbound messages
-- and reports sends, approval requests, turn progress and reviews back to it.
local bcn = require "bcn"
local http = require "bcn.http"
local attachments = require "bcn.attachments"

local POLL_TIMEOUT_MS = 30000
local RETRY_DELAY_MS = 200

local server
local agent = ".agent." .. bcn.instance.agent
local prepared, sends = {}, 0
local stopping = false

-- turn events go out in the order they arrive, one request at a time, so the
-- runner sees a turn's tool calls before its completion
local turns, head, tail = {}, 1, 0
local flushing, idle = false, {}

local function post(path, body)
	return http.request { method = "POST", url = server .. path, body = body }
end

local function flush()
	while not stopping do
		if head > tail then
			flushing = false
			bcn.wait(idle)
		else
			local body = turns[head]
			turns[head] = nil
			head = head + 1
			local ok, err = pcall(post, "/turn", body)
			if not ok and not stopping then
				bcn.log.warning("e2e-channel: turn event not delivered: %s", tostring(err))
			end
		end
	end
end

local function poll()
	while not stopping do
		local ok, res = pcall(http.request, { url = server .. "/updates", timeout_ms = POLL_TIMEOUT_MS })
		if stopping then
			break
		end
		if ok and res.status == 200 then
			for _, message in ipairs(bcn.json.decode(res.body)) do
				bcn.send(agent, "inbound", message)
			end
		else
			bcn.sleep(RETRY_DELAY_MS)
		end
	end
end

local quit = bcn.quit
bcn.quit = function()
	stopping = true
	bcn.wakeup(idle)
	quit()
end

bcn.start {
	connect = function(_, options)
		server = options.server
		bcn.fork(flush)
		bcn.fork(poll)
		post("/connected", bcn.json.encode { agent_id = bcn.instance.agent })
		return { id = "e2e-bot", name = "E2E Bot" }
	end,
	prepare_send = function(request)
		sends = sends + 1
		local id = "send-" .. sends
		prepared[id] = request
		return id, { { kind = "message", message = request } }
	end,
	send_part = function(id)
		local res = post("/send", bcn.json.encode(prepared[id]))
		if res.status ~= 200 then
			return nil, {
				kind = "channel_unavailable", message = "platform server answered " .. res.status,
				phase = "send", delivery = "not_sent", retryable = true,
			}
		end
		return { status = "confirmed", provider_message_id = res.body }
	end,
	release = function(id)
		prepared[id] = nil
	end,
	attachment = function(ref, opts)
		return attachments.download {
			url = server .. "/files/" .. ref, attachment_id = opts.attachment_id,
			name = opts.name, media_type = opts.media_type,
		}
	end,
	request_approval = function(request)
		local res = post("/approval", bcn.json.encode(request))
		if res.status ~= 200 then
			return { request_id = request.approval.request_id, decision = "rejected", reason = "channel_unavailable" }
		end
		local decision = bcn.json.decode(res.body)
		decision.request_id = request.approval.request_id
		return decision
	end,
	turn = function(_, event)
		tail = tail + 1
		turns[tail] = bcn.json.encode(event)
		if not flushing then
			flushing = true
			bcn.wakeup(idle)
		end
	end,
	reviewed = function(event)
		post("/reviewed", bcn.json.encode(event))
	end,
}
