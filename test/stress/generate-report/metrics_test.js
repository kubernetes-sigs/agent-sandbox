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

// Run with: node --test test/stress/generate-report/metrics_test.js
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

// Only the DOM operations the explorer uses, enough to exercise it without a browser.
class Element {
    constructor() {
        this.children = [];
        this.dataset = {};
        this.html = '';
        this.on = {};
    }
    set innerHTML(value) {
        this.html = value;
        this.children = [];
        this.canvas = value.includes('<canvas>') ? { getContext: () => this.canvas } : null;
        this.rate = { checked: value.includes('checked'), addEventListener: (name, fn) => { this.rate[name] = fn; } };
    }
    get innerHTML() { return this.html; }
    appendChild(child) { this.children.push(child); }
    replaceChild(child, old) { this.children[this.children.indexOf(old)] = child; }
    removeChild(child) { this.children.splice(this.children.indexOf(child), 1); }
    insertAdjacentHTML(position, html) { this.html += html; }
    addEventListener(name, fn) { this.on[name] = fn; }
    querySelector(selector) {
        // The stub does not parse HTML, so the container stands in for its one .watch-row.
        return { canvas: this.canvas, '.mx-rate': this.rate, '.watch-row': this }[selector];
    }
    querySelectorAll() {
        return [...(this.canvas ? [this.canvas] : []), ...this.children.flatMap(child => child.querySelectorAll())];
    }
    click() { this.onclick(); }
}

// fixture optionally replaces the default series: [{metric, t, v?}]. hash replaces the URL hash
// otherwise built from query.
async function loadExplorer(query, fixture, hash = '#q=' + encodeURIComponent(query)) {
    const elements = Object.fromEntries(['mx-status', 'mx-search', 'mx-results', 'mx-more'].map(id => [id, new Element()]));
    const charts = new Map();
    // Stands in for Chart.js layout: the y axis is as wide as its longest tick label, or as wide
    // as refit says Chart.js made it, and then afterFit may adjust it.
    class Chart {
        constructor(canvas, config) {
            this.canvas = canvas; this.config = config;
            charts.set(canvas, this); this.update();
        }
        static getChart(canvas) { return charts.get(canvas); }
        update() {
            const peak = Math.max(0, ...this.config.data.datasets.flatMap(ds => ds.data.map(pt => Math.abs(pt.y))));
            this.scales = { y: { chart: this, width: this.naturalWidth ?? String(Math.round(peak)).length * 7 } };
            this.config.options.scales.y.afterFit?.(this.scales.y);
        }
        // refit replays Chart.js laying out this one chart again, as it does after a legend click
        // or a resize, and its y axis coming out a different width.
        refit(naturalWidth) { this.naturalWidth = naturalWidth; this.update(); }
        destroy() { charts.delete(this.canvas); }
    }
    const series = (fixture || [
        { metric: 'early_gauge', t: [0, 600, 1200, 1800] },
        { metric: 'late_total', t: [900, 1200, 1500, 1800] },
        ...Array.from({ length: 105 }, (_, i) => ({ metric: `node_metric_${String(i).padStart(3, '0')}`, t: [0, 1800] })),
    ]).map(s => ({ source: 'node-exporter', instance: 'node-1', labelsStr: '', hay: s.metric, v: s.t.map((_, i) => i), ...s }));
    // As the indexer does, take the range from parseable timestamps only: ±Infinity with none.
    const times = series.flatMap(s => s.t).filter(Number.isFinite);
    const log = {
        series, families: new Map(series.map(s => [s.metric, { series: 1 }])),
        tMin: Math.min(...times), tMax: Math.max(...times),
    };
    // The page debounces input by 150 ms. Hold the callback so a test can fire a stale one.
    let pending = null;
    const context = vm.createContext({
        document: { getElementById: id => elements[id], createElement: () => new Element(), addEventListener() {} },
        window: { getSelection: () => '' },
        location: { hash },
        history: { replaceState() {} },
        URLSearchParams,
        setTimeout: fn => { pending = fn; },
        clearTimeout: () => { pending = null; },
        // Run a frame at once. The page asks for one only as the last step of afterFit.
        requestAnimationFrame: fn => { fn(); },
        Chart, readLog: async () => log,
    });
    for (const name of ['report.js', 'metrics-explorer.js']) {
        vm.runInContext(fs.readFileSync(path.join(__dirname, 'static', name), 'utf8'), context);
    }
    vm.runInContext('loadMetricsLog = readLog', context);
    const template = fs.readFileSync(path.join(__dirname, 'templates', 'metrics.html'), 'utf8');
    // The script ends with the async load, so its completion value is the promise to wait for.
    await vm.runInContext(template.match(/<script>([\s\S]*?)<\/script>/)[1]
        .replace('{{ metrics_log | tojson }}', '"metrics.jsonl"')
        .replace('{{ phases | tojson }}', '[]')
        .replace('{{ summary.startTime | tojson }}', '"2026-10-15T00:00:00Z"'), context);
    assert.notEqual(elements['mx-status'].textContent, 'load failed', elements['mx-results'].innerHTML);
    return { elements, charts, context, runTimers: () => pending?.() };
}

// type replays an edit in the search box: it arms the debounce without rendering anything.
function type(elements, text) {
    elements['mx-search'].value = text;
    elements['mx-search'].on.input();
}

// click replays a click on the chosen panel, metric row or series row. The page only walks up from
// the target with closest(), so a target that answers for those stands in for the DOM. Returns the
// query the click left behind.
function click({ elements }, { panel, row, series }) {
    const ancestors = {
        '.mx-panel': panel === undefined ? null : { dataset: { p: String(panel) } },
        'tr[data-s]': series === undefined ? null : { dataset: { s: String(series) } },
        '.watch-row-head': row === undefined ? null : { closest: () => ({ dataset: { g: String(row) } }) },
    };
    elements['mx-results'].on.click({ target: { closest: selector => ancestors[selector] } });
    return elements['mx-search'].value;
}

const rows = el => (el.innerHTML.match(/data-g=/g) || []).length;
const widths = charts => [...charts.values()].map(chart => chart.scales.y.width);

test('each panel can reveal every metric without changing the other panel', async () => {
    const { elements } = await loadExplorer('metric:node_metric ; metric:node_metric_0');
    // Both panels match node_metric_0xx, and the status counts those series once.
    assert.equal(elements['mx-status'].textContent, '2 panels, 105 / 107 series');
    const [first, second] = elements['mx-results'].children;
    const detail = first.children[0];
    const more = first.children.find(child => child.className === 'watch-more');
    assert.equal(rows(detail), 100);
    assert.equal(more.hidden, false);
    const otherHTML = second.children[0].innerHTML;
    more.click();
    assert.equal(rows(detail), 105);
    assert.match(detail.innerHTML, /data-g="104"[\s\S]*node_metric_104/);
    assert.equal(more.hidden, true);
    assert.equal(second.children[0].innerHTML, otherHTML);
});

test('a first load with no query lists every metric a page at a time', async () => {
    const { elements } = await loadExplorer(undefined, undefined, '#');
    assert.equal(elements['mx-status'].textContent, '107 metrics, 107 / 107 series');
    assert.equal(rows(elements['mx-results']), 100);
    elements['mx-more'].click();
    assert.equal(rows(elements['mx-results']), 107);
    assert.equal(elements['mx-more'].hidden, true);
});

test('stacked charts keep the run time range and the widest y axis as panels change', async () => {
    const { elements, charts, context } = await loadExplorer('metric:=late_total ; metric:=small_gauge ; metric:=big_gauge', [
        { metric: 'big_gauge', t: [0, 600, 1200, 1800], v: [0, 100000, 200000, 300000] },
        { metric: 'late_total', t: [900, 1200, 1500, 1800] },
        { metric: 'small_gauge', t: [600, 1200] },
    ]);
    const expect = width => {
        assert.deepEqual(widths(charts), Array(charts.size).fill(width));
        for (const { config } of charts.values()) {
            assert.deepEqual([config.options.scales.x.min, config.options.scales.x.max], [0, 1800]);
        }
    };
    expect(42);
    const lateDetail = elements['mx-results'].children[0].children[0];
    assert.equal(lateDetail.rate.checked, true);
    lateDetail.rate.checked = false;
    lateDetail.rate.change();
    expect(42);
    vm.runInContext('setSubQuery(1, "metric:=late_total")', context);
    expect(42);
    // Dropping the widest panel re-fits no chart, and the shared axis still shrinks.
    vm.runInContext('setQuery("metric:=late_total ; metric:=late_total")', context);
    assert.equal(charts.size, 2);
    expect(7);
});

test('stacked charts pin x to the whole-second run range, and one query fits its own data', async () => {
    const ab = (a, b) => [{ metric: 'a', t: a }, { metric: 'b', t: b }];
    for (const [query, fixture, min, max] of [
        ['metric:=late_total', undefined, undefined, undefined],
        // Equal bounds would be a zero-width axis.
        ['metric:=a ; metric:=b', ab([900], [900]), 899, 901],
        ['metric:=a ; metric:=b', ab([-2.531, 600.25], [900.5, 1812.437]), -3, 1813],
        // No parseable timestamp leaves no range to pin, but the y axes are still shared.
        ['metric:=a ; metric:=b', ab([NaN, NaN], [NaN, NaN]), undefined, undefined],
    ]) {
        const { charts } = await loadExplorer(query, fixture);
        assert.equal(charts.size, fixture ? 2 : 1);
        for (const { config } of charts.values()) {
            assert.deepEqual([config.options.scales.x.min, config.options.scales.x.max], [min, max]);
            assert.equal(typeof config.options.scales.y.afterFit, fixture ? 'function' : 'undefined');
        }
    }
});

test('a chart that re-fits wider on its own keeps the stacked y axes aligned', async () => {
    const { charts } = await loadExplorer('metric:=a ; metric:=b', [
        { metric: 'a', t: [0, 1800], v: [0, 90000000] },
        { metric: 'b', t: [0, 1800], v: [0, 1] },
    ]);
    assert.deepEqual(widths(charts), [56, 56]);
    // A legend click can leave decimals that need more room. A narrower page wraps the legend, so
    // fewer ticks fit and the coarser step rounds the maximum up to a longer label.
    const [big] = charts.values();
    big.refit(70);
    assert.deepEqual(widths(charts), [70, 70]);
});

test('clicks inside a panel narrow only that panel', async () => {
    const explorer = await loadExplorer('metric:=early_gauge instance:node-1 ; metric:node_metric_00 source:node-exporter');
    assert.equal(click(explorer, { panel: 0 }),
        'metric:=early_gauge instance:node-1 ; metric:node_metric_00 source:node-exporter');
    // click() supplies data-p and data-g itself, so check the rendered panel carries them.
    const panel = explorer.elements['mx-results'].children[1];
    assert.equal(panel.dataset.p, '1');
    assert.equal(panel.children[0].innerHTML.match(/data-g="3"[\s\S]*?mx-metric">([^<]+)/)[1], 'node_metric_003');
    // Metric rows index the clicked panel's own matches and keep only its filters.
    assert.equal(click(explorer, { panel: 1, row: 3 }),
        'metric:=early_gauge instance:node-1 ; metric:=node_metric_003 source:node-exporter');
    // Series 5 is node_metric_003, after early_gauge and late_total.
    assert.equal(click(explorer, { panel: 1, series: 5 }),
        'metric:=early_gauge instance:node-1 ; metric:=node_metric_003 source:=node-exporter instance:=node-1');
    assert.equal(explorer.elements['mx-status'].textContent, '2 panels, 2 / 107 series');
});

test('clicks without panels still rewrite the whole query', async () => {
    const explorer = await loadExplorer('metric:node_metric_00 source:node-exporter');
    assert.equal(click(explorer, { row: 3 }), 'metric:=node_metric_003 source:node-exporter');
    assert.equal(click(explorer, { series: 5 }), 'metric:=node_metric_003 source:=node-exporter instance:=node-1');
});

test('a semicolon inside a label value does not start a panel', async () => {
    const explorer = await loadExplorer('metric:node_metric_00 source:node-exporter');
    vm.runInContext("log.series[5].labels = { path: '/api;v=1' }", explorer.context);
    click(explorer, { series: 5 });
    assert.equal(explorer.elements['mx-status'].textContent, '1 metrics, 1 / 107 series');
});

test('locking a series leaves out a value holding whitespace and still matches it', async () => {
    const explorer = await loadExplorer('metric:=early_gauge ; metric:node_metric_00');
    // " ; " would also split off a panel if it reached the query.
    vm.runInContext("Object.assign(log.series[5], { instance: 'node ; 1', labels: { code: '500', path: '/a ; b' } })",
        explorer.context);
    assert.equal(click(explorer, { panel: 1, series: 5 }),
        'metric:=early_gauge ; metric:=node_metric_003 source:=node-exporter code:=500');
    assert.equal(explorer.elements['mx-status'].textContent, '2 panels, 2 / 107 series');
});

test('a hand-edited hash still yields its query', async () => {
    for (const [hash, want] of [
        // Browsers encode a typed fragment's spaces, which leaves a bare "%" among valid escapes.
        ['#q=metric%3A%3Dearly_gauge%20100%', 'metric:=early_gauge 100%'],
        // An escape that is not valid UTF-8 costs only itself: the panel separator survives.
        ['#q=%E0%A4%A', '�%A'],
        ['#q=path%3A%FF%20%3B%20metric%3A%3Dlate_total', 'path:� ; metric:=late_total'],
        // The hash decodes as a form body, which ends a value at "&" and reads "+" as a space.
        ['#q=path:/a&b', 'path:/a&b'],
        ['#q=le:+Inf', 'le:+Inf'],
        // A hash that carries no query leaves the search box alone.
        ['#section=metrics&q=ignored', undefined],
    ]) {
        // loadExplorer itself fails the test if the page reports "load failed".
        assert.equal((await loadExplorer(undefined, undefined, hash)).elements['mx-search'].value, want);
    }
});

test('a click goes by the rendered panels when the input holds an unrendered edit', async () => {
    for (const [rendered, typed, target, want] of [
        // The input no longer holds the rendered panels, so the edit is ignored.
        ['metric:=early_gauge ; metric:node_metric_00 ; metric:=late_total', 'metric:node_metric_00 ; metric:=late_total',
            { panel: 1, row: 3 }, 'metric:=early_gauge ; metric:=node_metric_003 ; metric:=late_total'],
        ['metric:node_metric_00 source:node-exporter', 'metric:node_metric_00 instance:node-1',
            { row: 3 }, 'metric:=node_metric_003 source:node-exporter'],
        // The input still holds the same panels, so an edit to another panel survives.
        ['metric:=early_gauge ; metric:node_metric_00', 'metric:=late_total ; metric:node_metric_00',
            { panel: 1, row: 3 }, 'metric:=late_total ; metric:=node_metric_003'],
    ]) {
        const explorer = await loadExplorer(rendered);
        type(explorer.elements, typed);
        assert.equal(click(explorer, target), want);
    }
});

test('a click cancels the pending debounce instead of rebuilding the view', async () => {
    const explorer = await loadExplorer('metric:=early_gauge');
    type(explorer.elements, 'metric:=late_total');
    click(explorer, { series: 0 });
    const [chart] = explorer.charts.values();
    explorer.runTimers();
    assert.deepEqual([...explorer.charts.values()], [chart]);
});

test('narrowing one panel keeps the other panels as they were', async () => {
    const explorer = await loadExplorer('metric:=late_total ; metric:node_metric');
    const results = explorer.elements['mx-results'];
    const [kept] = results.children;
    kept.children[0].rate.checked = false;
    kept.children[0].rate.change();
    click(explorer, { panel: 1, row: 3 });
    assert.equal(results.children[0], kept);
    assert.equal(kept.children[0].rate.checked, false);
    assert.equal(explorer.charts.size, 2);
});

test('switching from one query to panels renders every panel afresh', async () => {
    const explorer = await loadExplorer('metric:=early_gauge');
    vm.runInContext('setQuery("metric:=early_gauge ; metric:=late_total")', explorer.context);
    const results = explorer.elements['mx-results'];
    assert.deepEqual(results.children.map(child => child.className), ['mx-panel', 'mx-panel']);
    assert.doesNotMatch(results.innerHTML, /data-g=/);
    assert.equal(explorer.charts.size, 2);
});

test('a stacked panel collapses a lone series\' raw samples', async () => {
    // One timestamp did not parse. Its row must still render, not throw.
    const fixture = [{ metric: 'a', t: [0, NaN, 1800] }, { metric: 'b', t: [0, 1800] }];
    const stacked = await loadExplorer('metric:=a ; metric:=b', fixture);
    const [first, second] = stacked.elements['mx-results'].children.map(panel => panel.children[0].innerHTML);
    assert.match(second, /<details style=[\s\S]*<th>Δ\/s<\/th>/);
    assert.equal((first.match(/<tr><td>/g) || []).length, 3);
    assert.match(first, /<td>—<\/td>/);
    const single = await loadExplorer('metric:=a', fixture);
    assert.match(single.elements['mx-results'].children[0].innerHTML, /<details open style=[\s\S]*<th>Δ\/s<\/th>/);
});
