// Unit test for the push handler of web/sw.js: what each push shows, replaces
// and closes. The worker runs in a vm with a stand-in for the browser's
// notification list, where showing a tag again replaces the earlier one.
const assert = require('assert');
const fs = require('fs');
const path = require('path');
const vm = require('vm');

function worker() {
    const listeners = {};
    let shown = [];
    const self = {
        addEventListener: (type, listener) => { listeners[type] = listener; },
        registration: {
            showNotification: async (title, options) => {
                if (options.tag) shown = shown.filter((n) => n.tag !== options.tag);
                const notification = { title, ...options, close: () => { shown = shown.filter((n) => n !== notification); } };
                shown.push(notification);
            },
            getNotifications: async ({ tag }) => shown.filter((n) => n.tag === tag),
        },
    };
    const source = fs.readFileSync(path.join(__dirname, '..', 'web', 'sw.js'), 'utf8');
    vm.runInNewContext(source, { self, console });
    return {
        push: async (payload) => {
            const pending = [];
            listeners.push({ data: { json: () => payload }, waitUntil: (promise) => pending.push(promise) });
            await Promise.all(pending);
        },
        shown: () => shown,
    };
}

const notice = (id, sessionId = '') => ({
    title: `notice ${id}`,
    body: 'body',
    data: { notification_id: String(id), session_id: sessionId, type: 'info', link: '' },
});

const tests = {
    'without a session, the same push twice shows once and does not alert again': async () => {
        const sw = worker();
        await sw.push(notice(1));
        await sw.push(notice(1));
        assert.strictEqual(sw.shown().length, 1);
        assert.strictEqual(sw.shown()[0].tag, 'notification-1');
        assert.strictEqual(sw.shown()[0].renotify, false);
    },
    'without a session, different notifications stay side by side': async () => {
        const sw = worker();
        await sw.push(notice(1));
        await sw.push(notice(2));
        assert.strictEqual(sw.shown().length, 2);
    },
    'in a session, a newer notification replaces the earlier one and alerts': async () => {
        const sw = worker();
        await sw.push(notice(1, 'a'));
        await sw.push(notice(2, 'a'));
        assert.deepStrictEqual(sw.shown().map((n) => n.title), ['notice 2']);
        assert.strictEqual(sw.shown()[0].tag, 'session-a');
        assert.strictEqual(sw.shown()[0].renotify, true);
    },
    'a cancel closes only the notification of its session': async () => {
        const sw = worker();
        await sw.push(notice(1));
        await sw.push(notice(2, 'a'));
        await sw.push({ action: 'cancel', data: { session_id: 'a' } });
        assert.deepStrictEqual(sw.shown().map((n) => n.title), ['notice 1']);
    },
    'a push without ids, such as the test one, has no tag': async () => {
        const sw = worker();
        await sw.push({ title: 'test', body: 'body', data: { type: 'test' } });
        assert.strictEqual(sw.shown()[0].tag, undefined);
        assert.strictEqual(sw.shown()[0].renotify, false);
    },
};

(async () => {
    for (const [name, test] of Object.entries(tests)) {
        await test();
        console.log(`ok - ${name}`);
    }
})().catch((error) => {
    console.error(error);
    process.exit(1);
});
