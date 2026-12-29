const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const {join} = require('node:path');
const {test} = require('node:test');
const {runInNewContext} = require('node:vm');

for (const file of ['js/download.js', 'build/js/download.js']) {
    test(`${file} submits the current Skip Multi-Season setting`, async () => {
        const source = readFileSync(join(__dirname, '../pkg/server/assets', file), 'utf8');
        const fields = {skipMultiSeason: {checked: false}};
        const requests = [];
        const manager = runInNewContext(source + '\nnew DownloadManager("/downloads")', {
            FormData, URLSearchParams,
            document: {
                getElementById(id) {
                    return fields[id] ?? {value: '', files: [], addEventListener() {}};
                }
            },
            localStorage: {getItem: () => null},
            window: {
                location: {search: ''},
                decypharrUtils: {
                    setButtonLoading() {},
                    createToast() {},
                    async fetcher(url, {body}) {
                        requests.push([url, body.get('skipMultiSeason')]);
                        return {ok: true, json: async () => [{status: 'success'}]};
                    }
                }
            }
        });

        for (const checked of [true, false]) {
            manager.refs.magnetURI.value = 'magnet:?xt=urn:btih:' + 'a'.repeat(40);
            fields.skipMultiSeason.checked = checked;
            await manager.handleSubmit({preventDefault() {}});
        }
        assert.deepEqual(requests, [['/api/add', 'true'], ['/api/add', 'false']]);
    });
}
