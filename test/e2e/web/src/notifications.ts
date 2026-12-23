
const initialReconnectInterval = () => 3 + 2 * Math.random();

export const dial = (retryCount: number, messageReceived: (message: string, error: Error | null) => void): WebSocket => {

	const reconnectInterval = retryCount === 0 ? initialReconnectInterval() : Math.exp(retryCount);

	let conn = new WebSocket(`ws://${location.host}/ws/connect`);

	conn.addEventListener("close", ev => {
		console.log(`WebSocket Disconnected code: ${ev.code}, reason: ${ev.reason}`, true);
		// After any code: 1001 means that the gateway is stopping, and another instance can take over.
		console.log("Reconnecting in ", reconnectInterval);
		setTimeout(() => {
			conn = dial(retryCount + 1, messageReceived);
		}, reconnectInterval * 1000);
	});

	conn.addEventListener("open", () => {
		console.info("websocket connected");
		retryCount = 0;
	});

	// This is where we handle messages received.
	conn.addEventListener("message", ev => {
		if (typeof ev.data !== "string") {
			console.error("unexpected message type", typeof ev.data);
			return;
		}
		console.log(ev.data);
		messageReceived(ev.data, null);
	});

	return conn;
};
