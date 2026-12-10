// Copyright 2025 Flant JSC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package shell_operator

import (
	"github.com/go-chi/chi/v5"

	"github.com/flant/shell-operator/pkg/api"
)

func (op *ShellOperator) registerMetricRoutes(router chi.Router, protection *api.Protection) {
	router.Group(func(r chi.Router) {
		if protection != nil {
			r.Use(protection.Require(api.AccessMetrics))
		}
		r.Get("/metrics", op.MetricStorage.Handler().ServeHTTP)
		r.Get("/metrics/hooks", op.HookMetricStorage.Handler().ServeHTTP)
	})
}
