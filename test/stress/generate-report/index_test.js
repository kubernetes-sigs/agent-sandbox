/*
 Copyright 2026 The Kubernetes Authors.

 Licensed under the Apache License, Version 2.0 (the "License");
 you may not use this file except in compliance with the License.
 You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

 Unless required by applicable law or agreed to in writing, software
 distributed under the License is distributed on an "AS IS" BASIS,
 WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 See the License for the specific language governing permissions and
 limitations under the License.
*/

// Run with: node --test test/stress/generate-report/index_test.js
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

// Run the overview script with the same phase data the template gets from summary.json.
function phaseTable(phases) {
    const template = fs.readFileSync(path.join(__dirname, 'templates', 'index.html'), 'utf8');
    const script = template.match(/<script>([\s\S]*?)<\/script>/)[1]
        .replace('{{ summary.phases | tojson }}', JSON.stringify(phases))
        .replace('{{ sandbox_percentiles | tojson }}', '[]');
    let table;
    vm.runInNewContext(script, {
        renderTable(selector, columns, rows) {
            if (selector === '#phases-table') table = { columns, rows };
        },
    });
    return table;
}

const label = 'Time to all claims Ready (s)';
const burst = { kind: 'claims-warm', name: 'claims-warm-label:repeat', requested: 300, ready: 300 };

test('warm bursts show time to all Ready alongside the full phase duration', () => {
    const { columns, rows } = phaseTable([
        { ...burst, durationSeconds: 36.426, timeToAllReadySeconds: 1.8962 },
        { ...burst, timeToAllReadySeconds: 0 },
    ]);
    const duration = columns.find(c => c.key === 'durationSeconds');
    const allReady = columns.find(c => c.label === label);
    assert.equal(duration.render(rows[0][duration.key]), '36.43');
    assert.ok(allReady);
    assert.equal(rows[0][allReady.key], 1.8962);
    assert.equal(allReady.render(rows[0][allReady.key], rows[0]), '1.90');
    assert.equal(allReady.render(rows[1][allReady.key], rows[1]), '0.00');
});

test('incomplete bursts, missing measurements and other phases have no numeric sort value', () => {
    const { columns, rows } = phaseTable([
        { ...burst, ready: 299, timeToAllReadySeconds: 2 },
        { ...burst, ready: 0 },
        burst,
        { ...burst, timeToAllReadySeconds: null },
        { kind: 'probe', requested: 1, ready: 1, timeToAllReadySeconds: 0.2 },
    ]);
    const allReady = columns.find(c => c.label === label);
    assert.ok(allReady);
    const expected = ['Incomplete', 'Incomplete', 'N/A', 'N/A', '-'];
    rows.forEach((row, i) => {
        assert.equal(row[allReady.key], null);
        assert.equal(allReady.render(row[allReady.key], row), expected[i]);
    });
});

test('reports without a warm burst keep the existing columns', () => {
    const { columns } = phaseTable([
        { kind: 'probe' },
        { kind: 'claims-warm-sustained' },
        { name: 'claims-warm', timeToAllReadySeconds: 2 },
    ]);
    assert.ok(!columns.some(c => c.label === label));
});
