-- Forwards audit records and harness events to the acceptance runner in arrival order.
local bcn = require "bcn"
local http = require "bcn.http"

local server
local forward = bcn.queue("forward")

local function post(line)
	forward(function()
		pcall(http.request, { method = "POST", url = server .. "/audit", body = line, timeout_ms = 5000 })
	end)
end

-- let every queued record go out before the tap stops
local quit = bcn.quit
bcn.quit = function()
	forward(function() end)
	quit()
end

bcn.start({
	start = function(opts)
		server = opts.server
		bcn.audit.subscribe("raw")
		bcn.events.subscribe("harness.")
		-- the runner waits for this before it talks to the node
		forward(function()
			pcall(http.request, { method = "POST", url = server .. "/ready", body = "", timeout_ms = 5000 })
		end)
		return true
	end,
	audit = function(_, _, line)
		post(line)
	end,
	event = function(record)
		-- events carry no audit stamp; observing them here is when the tap saw them
		record.level = "info"
		record.observed_at_ms = bcn.now()
		post(bcn.json.encode(record))
	end,
})
