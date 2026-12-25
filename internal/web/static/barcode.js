// The barcode scanner on the add-item form.
//
// Frames go from the camera to a canvas to a decoder running on this page, and
// nowhere else: the only thing that leaves is the number, through the same form
// somebody would type it into. The decoder is the same in every browser (the
// built-in BarcodeDetector is missing from most), and is not fetched until the
// first scan.
(function () {
	"use strict";

	var scan = document.getElementById("barcode-scan");
	if (!scan) { return; }
	var form = document.getElementById("barcode-form");
	var dialog = document.getElementById("barcode-dialog");
	var video = document.getElementById("barcode-video");
	var status = document.getElementById("barcode-status");
	var message = document.getElementById("barcode-message");
	var digits = form.elements.namedItem("barcode");
	var format = form.elements.namedItem("format");

	// The decoder's names for what it read, and the server's.
	var FORMATS = { EAN13: "ean13", EAN8: "ean8", UPCA: "upca", UPCE: "upce" };
	var READER = {
		formats: Object.keys(FORMATS),
		tryHarder: true,
		maxNumberOfSymbols: 1
	};
	var MAX_EDGE = 1280;
	var FRAME_GAP = 120;

	var TYPE_IT = " You can type the digits instead.";
	var MESSAGES = {
		insecure: "The camera only works when Wishbone is opened over https.",
		missing: "This browser cannot use a camera here.",
		denied: "Wishbone was not allowed to use the camera. That can be changed in the browser's settings for this site.",
		none: "No camera was found on this device.",
		busy: "The camera could not be started. Another app may be using it.",
		decoder: "The barcode scanner could not be loaded.",
		stopped: "The camera stopped working."
	};

	// The scan in progress, or null. Everything asynchronous checks its own
	// scan's done flag rather than this, because by the time a permission prompt
	// is answered there may be a different scan here.
	var current = null;
	var decoder = null;

	function say(text) {
		message.textContent = text;
		message.hidden = !text;
	}

	function problem(kind) {
		var err = new Error(kind);
		err.kind = kind;
		return err;
	}

	function messageFor(err) {
		if (err && err.kind) { return MESSAGES[err.kind]; }
		switch (err && err.name) {
		case "NotAllowedError":
		case "SecurityError":
			return MESSAGES.denied;
		case "NotFoundError":
		case "OverconstrainedError":
			return MESSAGES.none;
		default:
			return MESSAGES.busy;
		}
	}

	function loadDecoder() {
		if (decoder) { return decoder; }
		var wasm = scan.getAttribute("data-decoder-wasm");
		decoder = new Promise(function (resolve, reject) {
			var script = document.createElement("script");
			script.src = scan.getAttribute("data-decoder-src");
			script.onload = resolve;
			script.onerror = reject;
			document.head.appendChild(script);
		}).then(function () {
			// Left alone, the library fetches its wasm from a CDN. There is only
			// one file to locate, and this is where it is.
			return window.ZXingWASM.prepareZXingModule({
				overrides: { locateFile: function () { return wasm; } },
				fireImmediately: true
			});
		}).then(function () {
			return window.ZXingWASM;
		}).catch(function (err) {
			console.warn("barcode decoder failed to load:", err);
			decoder = null; // so the next scan tries again
			throw problem("decoder");
		});
		return decoder;
	}

	function stopTracks(stream) {
		stream.getTracks().forEach(function (track) { track.stop(); });
	}

	// The one way a scan ends, whatever ended it.
	function stop(s) {
		if (!s || s.done) { return; }
		s.done = true;
		current = null;
		clearTimeout(s.timer);
		if (s.stream) { stopTracks(s.stream); }
		video.pause();
		video.srcObject = null;
		if (dialog.open) { dialog.close(); }
	}

	function fail(s, err) {
		if (s.done) { return; }
		stop(s);
		say(messageFor(err) + TYPE_IT);
	}

	function openCamera(s) {
		return navigator.mediaDevices.getUserMedia({
			audio: false,
			video: {
				facingMode: { ideal: "environment" },
				width: { ideal: 1280 },
				height: { ideal: 720 }
			}
		}).then(function (stream) {
			// Allowed after the dialog was closed: turn it straight off again.
			if (s.done) { stopTracks(stream); return; }
			s.stream = stream;
			stream.getTracks().forEach(function (track) {
				track.addEventListener("ended", function () { fail(s, problem("stopped")); });
			});
			// Safari reads these as properties, not only as attributes.
			video.muted = true;
			video.playsInline = true;
			video.srcObject = stream;
			return video.play();
		});
	}

	function readFrame(s, reader) {
		if (s.done) { return; }
		var again = function () {
			if (!s.done) { s.timer = setTimeout(function () { readFrame(s, reader); }, FRAME_GAP); }
		};
		var w = video.videoWidth, h = video.videoHeight;
		if (video.readyState < 2 || !w || !h) { again(); return; }

		var scale = Math.min(1, MAX_EDGE / Math.max(w, h));
		s.canvas.width = Math.round(w * scale);
		s.canvas.height = Math.round(h * scale);
		var ctx = s.canvas.getContext("2d", { willReadFrequently: true });
		ctx.drawImage(video, 0, 0, s.canvas.width, s.canvas.height);

		reader.readBarcodes(ctx.getImageData(0, 0, s.canvas.width, s.canvas.height), READER)
			.then(function (results) {
				if (s.done) { return; }
				var hit = results.filter(function (r) { return r.isValid && FORMATS[r.format]; })[0];
				if (!hit) { again(); return; }
				stop(s);
				digits.value = hit.text;
				format.value = FORMATS[hit.format];
				window.htmx.trigger(form, "submit");
			})
			.catch(function (err) {
				console.warn("barcode decoder failed:", err);
				fail(s, problem("decoder"));
			});
	}

	function start() {
		if (current) { return; }
		say("");
		if (!window.isSecureContext) { say(MESSAGES.insecure + TYPE_IT); return; }
		if (!navigator.mediaDevices || !navigator.mediaDevices.getUserMedia ||
			typeof dialog.showModal !== "function") {
			say(MESSAGES.missing + TYPE_IT);
			return;
		}
		if (typeof WebAssembly !== "object") { say(MESSAGES.decoder + TYPE_IT); return; }

		var s = { done: false, stream: null, timer: 0, canvas: document.createElement("canvas") };
		current = s;
		status.textContent = "Starting the camera. Your browser may ask for permission.";
		dialog.showModal();
		Promise.all([loadDecoder(), openCamera(s)]).then(function (ready) {
			if (s.done) { return; }
			status.textContent = "Hold the barcode steady in the picture.";
			readFrame(s, ready[0]);
		}).catch(function (err) { fail(s, err); });
	}

	scan.addEventListener("click", start);
	document.getElementById("barcode-cancel").addEventListener("click", function () { stop(current); });
	// Escape, and anything else that closes the dialog.
	dialog.addEventListener("cancel", function () { stop(current); });
	dialog.addEventListener("close", function () { stop(current); });
	window.addEventListener("pagehide", function () { stop(current); });
	// An installed app sent to the background may never see pagehide.
	document.addEventListener("visibilitychange", function () {
		if (document.visibilityState === "hidden") { stop(current); }
	});

	// Edited digits are typed digits: what the scanner saw no longer applies.
	digits.addEventListener("input", function () { format.value = ""; });

	// A lookup the server never answered would otherwise just do nothing.
	// On the document, because the buttons that settle a question sit in the item
	// form rather than in this one.
	function onLookup(name, fn) {
		document.addEventListener(name, function (ev) {
			var request = ev.detail && ev.detail.requestConfig;
			if (request && request.path === form.getAttribute("hx-post")) { fn(); }
		});
	}
	onLookup("htmx:beforeRequest", function () { say(""); });
	["htmx:sendError", "htmx:responseError"].forEach(function (name) {
		onLookup(name, function () {
			say("The lookup did not go through. Reload the page and try again, or fill the form in by hand.");
		});
	});
})();
