/*
 * Teleport
 * Copyright (C) 2026  Gravitational, Inc.
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 */

package cache

import (
	"slices"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/gravitational/teleport"
	"github.com/gravitational/teleport/lib/services"
)

// Fanout volume label values. See isHighVolumeResource.
const (
	fanoutVolumeHigh = "high"
	fanoutVolumeLow  = "low"
)

var (
	fanoutLabels = []string{teleport.TagCacheComponent, teleport.TagVolume}

	fanoutWatchersDesc = prometheus.NewDesc(
		prometheus.BuildFQName(teleport.MetricNamespace, "cache", "fanout_watchers"),
		"Number of watchers subscribed to a cache fanout.",
		fanoutLabels, nil,
	)
	fanoutBufferedDesc = prometheus.NewDesc(
		prometheus.BuildFQName(teleport.MetricNamespace, "cache", "fanout_buffered_events"),
		"Number of events held in a cache fanout's ring buffer.",
		fanoutLabels, nil,
	)
	fanoutBacklogDesc = prometheus.NewDesc(
		prometheus.BuildFQName(teleport.MetricNamespace, "cache", "fanout_backlog_events"),
		"Number of events in a cache fanout's overflow backlog. Non-zero means a watcher is falling behind.",
		fanoutLabels, nil,
	)
)

var fanoutStats fanoutStatsCollector

// fanoutGauges are the gauge values for a fanoutKey.
type fanoutGauges struct{ watchers, buffered, backlog uint64 }

// fanoutStatsCollector exports fanout metrics for all caches. Values are computed
// on scrape and summed per target and volume. Closed targets are exported as zero.
type fanoutStatsCollector struct {
	mu     sync.Mutex
	caches map[string][]*Cache
}

func (f *fanoutStatsCollector) add(c *Cache) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.caches == nil {
		f.caches = make(map[string][]*Cache)
	}
	f.caches[c.target] = append(f.caches[c.target], c)
}

func (f *fanoutStatsCollector) remove(c *Cache) {
	f.mu.Lock()
	defer f.mu.Unlock()
	caches, ok := f.caches[c.target]
	if !ok {
		return
	}
	f.caches[c.target] = slices.DeleteFunc(caches, func(e *Cache) bool { return e == c })
}

// Describe implements prometheus.Collector.
func (f *fanoutStatsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- fanoutWatchersDesc
	ch <- fanoutBufferedDesc
	ch <- fanoutBacklogDesc
}

// Collect implements prometheus.Collector.
func (f *fanoutStatsCollector) Collect(ch chan<- prometheus.Metric) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for target, caches := range f.caches {
		var high, low fanoutGauges
		for _, c := range caches {
			s := c.eventsFanout.Stats()
			high.backlog += s.Backlog
			high.buffered += s.Buffered
			high.watchers += s.Cursors

			// Watchers are distributed across low-volume shards, but every shard
			// receives every low-volume event, so buffered and backlog use the
			// largest shard rather than the sum.
			var shards fanoutGauges
			c.lowVolumeEventsFanout.ForEach(func(fo *services.FanoutV2) {
				s := fo.Stats()
				shards.watchers += s.Cursors
				shards.buffered = max(shards.buffered, s.Buffered)
				shards.backlog = max(shards.backlog, s.Backlog)
			})
			low.backlog += shards.backlog
			low.buffered += shards.buffered
			low.watchers += shards.watchers
		}
		f.emit(ch, target, fanoutVolumeHigh, high)
		f.emit(ch, target, fanoutVolumeLow, low)
	}
}

func (f *fanoutStatsCollector) emit(ch chan<- prometheus.Metric, target, volume string, v fanoutGauges) {
	ch <- prometheus.MustNewConstMetric(fanoutWatchersDesc, prometheus.GaugeValue, float64(v.watchers), target, volume)
	ch <- prometheus.MustNewConstMetric(fanoutBufferedDesc, prometheus.GaugeValue, float64(v.buffered), target, volume)
	ch <- prometheus.MustNewConstMetric(fanoutBacklogDesc, prometheus.GaugeValue, float64(v.backlog), target, volume)
}
