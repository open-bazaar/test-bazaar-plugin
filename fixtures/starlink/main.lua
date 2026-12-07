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

bcn.start({
	start = function(opts)
		server = opts.server
		bcn.audit.subscribe("raw")
		bcn.events.subscribe("harness.")
		return true
	end,
	audit = function(_, _, line)
		post(line)
	end,
	event = function(record)
		record.level = "info"
		post(bcn.json.encode(record))
	end,
})
